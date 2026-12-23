package main

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/antchfx/htmlquery"
	"github.com/asymmetric/nixpkgs-update-notifier/regexes"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/net/html"
)

var mainURL = flag.String("url", "https://nixpkgs-update-logs.nixos.org", "Webpage with logs")
var packagesURL = flag.String("packages-url", "https://channels.nixos.org/nixos-unstable/packages.json.br", "URL of the packages.json.br of a channel")
var dbPath = flag.String("db", "data.db", "Path to the DB file")
var checkErrorsTickerOpt = flag.Duration("timers.check-errors", 24*time.Hour, "How often to check for new errors")
var jsonTickerOpt = flag.Duration("timers.fetch-packages", 5*time.Minute, "How often to fetch packages.json.br")
var once = flag.Bool("once", false, "Check for new errors once, and exit. Fails if something could not be checked or sent")
var retryPause = flag.Duration("retry-pause", 10*time.Second, "How long to wait before trying a request again, which happens once after a timeout or HTTP status 429 or 5xx")
var debug = flag.Bool("debug", false, "Enable debug logging")

var db *sql.DB

// The timeouts include reading the body, so that a stalled server cannot block everything.
var (
	httpClient = &http.Client{Timeout: 30 * time.Second}
	// packages.json.br is a lot larger than the pages of the log site.
	packagesClient = &http.Client{Timeout: 2 * time.Minute}
)

// TODO: rename last_visited to last_log_date?
// Ensure invariant: a subscription can't be added before the corresponding package has had its last_visited column set.
// Otherwise we have cases where Scan fails (because it can't cast NULL to a string), and also we can end up sending notifications for old errors.
//
//go:embed db/schema.sql
var ddl string

// These are abstracted so that we can pass a different function in tests.
type handlers struct {
	// Fetches latest log for a URL.
	logFetcher func(context.Context, string) (buildLog, error)
	// Fetches last log date for a URL.
	dateFetcher func(context.Context, string) (string, error)
}

var h handlers

// Populated by fetchPackagesJSON.
var mIndex maintainerIndex

func init() {
	// default handlers
	h = handlers{
		logFetcher:  fetchLatestLog,
		dateFetcher: fetchLatestLogDate,
	}
}

func main() {
	flag.Parse()

	setupLogger()

	// Flags after them would be ignored.
	if flag.NArg() > 0 {
		fatal(fmt.Errorf("unexpected arguments: %q", flag.Args()))
	}

	ctx := context.Background()

	if *appriseTest {
		if err := sendAppriseTest(); err != nil {
			fatal(err)
		}

		return
	}
	if *appriseDryRun {
		if err := dryRunApprise(ctx, os.Stdout); err != nil {
			logErrors(err)
			os.Exit(1)
		}

		return
	}

	n, err := setupApprise()
	if err != nil {
		fatal(err)
	}

	if err := setupDB(ctx, fmt.Sprintf("file:%s", *dbPath)); err != nil {
		fatal(err)
	}
	defer db.Close()

	if *once {
		if err := errors.Join(fetchFollowed(ctx), checkErrors(ctx, n)); err != nil {
			logErrors(err)
			db.Close()
			os.Exit(1)
		}

		return
	}

	updateTicker := time.NewTicker(*checkErrorsTickerOpt)
	optimizeTicker := time.NewTicker(24 * time.Hour)
	jsonTicker := time.NewTicker(*jsonTickerOpt)
	slog.Debug("delay set", "value", *checkErrorsTickerOpt)

	slog.Info("initialized", "delay", checkErrorsTickerOpt)

	logErrors(fetchFollowed(ctx))
	logErrors(checkErrors(ctx, n))

	for {
		select {
		case <-updateTicker.C:
			slog.Info("new ticker run")
			logErrors(checkErrors(ctx, n))
		case <-jsonTicker.C:
			// NOTE: in theory, this could be done in a goroutine, but in practice,
			// the program is idling so often that it's not really necessary.
			logErrors(fetchFollowed(ctx))
		case <-optimizeTicker.C:
			slog.Info("optimizing DB")
			if _, err := db.ExecContext(ctx, "PRAGMA optimize;"); err != nil {
				panic(err)
			}
		}
	}
}

// fetchFollowed updates the maintainer index, if it is needed.
func fetchFollowed(ctx context.Context) error {
	if *appriseFollow == "" {
		return nil
	}
	if err := fetchPackagesJSON(ctx); err != nil {
		return fmt.Errorf("fetching packages.json: %w", err)
	}

	return nil
}

// checkErrors does as much as it can, e.g. it still sends what is queued when
// the log site is down, and returns everything that went wrong.
func checkErrors(ctx context.Context, n appriseNotifier) error {
	var errs []error
	if err := storeAttrPaths(ctx, *mainURL); err != nil {
		errs = append(errs, fmt.Errorf("fetching the list of packages: %w", err))
		if isTimeout(err) {
			// The other pages would most likely time out one after the other, too.
			return errors.Join(append(errs, n.flush(ctx))...)
		}
	}
	errs = append(errs, syncAppriseSubs(ctx), updateSubs(ctx), n.flush(ctx))

	return errors.Join(errs...)
}

// logErrors logs each of the errors that were joined into err.
func logErrors(err error) {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, err := range joined.Unwrap() {
			logErrors(err)
		}
	} else if err != nil {
		slog.Error("error", "err", err)
	}
}

// scrapes the main page, saving package names to db
//
// Packages that are no longer on the page are kept, but marked as such.
func storeAttrPaths(ctx context.Context, url string) error {
	hrefs, err := fetchListing(ctx, url)
	if err != nil {
		return err
	}

	var aps []string
	for _, href := range hrefs {
		if ap := strings.TrimSuffix(href, "/"); !regexes.Ignore().MatchString(ap) {
			aps = append(aps, ap)
		}
	}
	slog.Info("storing attr paths", "count", len(aps))
	if len(aps) == 0 {
		return errors.New("the list is empty")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE packages SET listed = FALSE"); err != nil {
		fatal(err)
	}
	for _, ap := range aps {
		if _, err := tx.ExecContext(ctx, "INSERT INTO packages(attr_path) VALUES (?) ON CONFLICT DO UPDATE SET listed = TRUE", ap); err != nil {
			fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		fatal(err)
	}

	return nil
}

// Iterates over subscribed-to packages, and fetches their latest log, printing out whether it contained an error.
// It also updates the packages.last_visited column.
//
// A package that cannot be checked does not keep the others from being checked.
func updateSubs(ctx context.Context) error {
	rows, err := db.QueryContext(ctx, "SELECT attr_path FROM subscriptions JOIN packages USING (attr_path) WHERE listed ORDER BY attr_path")
	if err != nil {
		fatal(err)
	}
	defer rows.Close()

	aps := make([]string, 0)
	for rows.Next() {
		var ap string
		if err := rows.Scan(&ap); err != nil {
			fatal(err)
		}
		aps = append(aps, ap)
	}
	if err := rows.Err(); err != nil {
		fatal(err)
	}

	var errs []error
	for _, ap := range aps {
		url := packageURL(ap)
		// TODO: make async
		// TODO: we could sometimes avoid fetching altogether if we passed last_visited
		log, err := h.logFetcher(ctx, url)
		if err != nil {
			if errors.Is(err, errNoLogs) {
				slog.Info("package has no logs, skipping", "ap", ap)
			} else {
				errs = append(errs, fmt.Errorf("checking %s: %w", ap, err))
			}

			continue
		}

		// avoid duplicate notifications by ensuring we haven't already notified for this log
		var lv string
		if err := db.QueryRowContext(ctx, "SELECT last_visited FROM packages WHERE attr_path = ?", ap).Scan(&lv); err != nil {
			fatal(err)
		}
		if log.date > lv {
			if log.failed {
				slog.Info("new log", "err", true, "url", logURL(ap, log.date))
				queueFailure(ctx, newFailure(ap, log))
			} else if mayGrow(log.date) {
				slog.Info("new log, will be read again because it might not be complete", "url", logURL(ap, log.date))

				continue
			} else {
				slog.Info("new log", "err", false, "url", logURL(ap, log.date))
			}

			if _, err := db.ExecContext(ctx, "UPDATE packages SET last_visited = ? WHERE attr_path = ?", log.date, ap); err != nil {
				fatal(err)
			}
		} else {
			slog.Info("no new log", "url", url, "date", log.date)
		}
	}

	return errors.Join(errs...)
}

// buildLog is one run of nixpkgs-update for a package.
type buildLog struct {
	date string
	// Whether the log contains an error.
	failed bool
	body   []byte
}

// Given a package URL, it returns the latest log.
//
// It works by:
// - fetching package page
// - finding latest log
// - fetching latest log
//
// Therefore, it makes 2 HTTP requests.
func fetchLatestLog(ctx context.Context, url string) (buildLog, error) {
	// First HTTP request, returns URL of latest log
	purl, err := fetchLatestLogURL(ctx, url)
	if err != nil {
		return buildLog{}, err
	}

	slog.Debug("fetching log", "url", purl)

	body, err := fetchLog(ctx, purl)
	if err != nil {
		return buildLog{}, err
	}

	return buildLog{date: getDate(purl), failed: regexes.Error().Match(body), body: body}, nil
}

var errNoLogs = errors.New("no logs found")

// Given the URL of a package, it returns the URL of the latest log, or errNoLogs if there isn't one.
//
// It does this by parsing the fetched HTML and getting the link with the latest date.
//
// Therefore, it makes 1 HTTP request.
func fetchLatestLogURL(ctx context.Context, url string) (string, error) {
	hrefs, err := fetchListing(ctx, url)
	if err != nil {
		return "", err
	}

	var latest string
	for _, href := range hrefs {
		if logName.MatchString(href) {
			latest = max(latest, href)
		}
	}
	if latest == "" {
		return "", errNoLogs
	}

	return fmt.Sprintf("%s/%s", url, latest), nil
}

// The names sort by date.
var logName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.log$`)

// fetchListing returns the links on a page of the log site, which are directory indexes.
//
// It fails if the page is something else, e.g. a maintenance page.
func fetchListing(ctx context.Context, url string) (hrefs []string, err error) {
	body, err := makeRequest(ctx, url)
	if err != nil {
		return nil, err
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	for _, n := range htmlquery.Find(doc, "//a/@href") {
		hrefs = append(hrefs, htmlquery.InnerText(n))
	}
	if !slices.Contains(hrefs, "../") {
		return nil, fmt.Errorf("%s is not a directory index", url)
	}

	return hrefs, nil
}

// The log site shows logs while they are being written. This is how long after
// the start of the day in its name a log is considered complete, i.e. the bot
// has at least a day for a package.
const maxLogAge = 48 * time.Hour

func mayGrow(date string) bool {
	start, err := time.Parse(time.DateOnly, date)

	return err == nil && time.Since(start) < maxLogAge
}

// Given a URL of a package, it returns the date of the latest log, whose failure is not new.
//
// If that log might still fail, it returns "", so that it is new on the next check.
func fetchLatestLogDate(ctx context.Context, url string) (string, error) {
	log, err := fetchLatestLog(ctx, url)
	if err != nil {
		return "", err
	}
	if !log.failed && mayGrow(log.date) {
		return "", nil
	}

	return log.date, nil
}
