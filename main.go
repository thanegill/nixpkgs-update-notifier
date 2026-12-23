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
	"strings"
	"time"

	"github.com/antchfx/htmlquery"
	"github.com/asymmetric/nixpkgs-update-notifier/regexes"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/net/html"
)

var mainURL = flag.String("url", "https://nixpkgs-update-logs.nix-community.org", "Webpage with logs")
var dbPath = flag.String("db", "data.db", "Path to the DB file")
var checkErrorsTickerOpt = flag.Duration("timers.check-errors", 24*time.Hour, "How often to check for new errors")
var jsonTickerOpt = flag.Duration("timers.fetch-packages", 5*time.Minute, "How often to fetch packages.json.br")
var once = flag.Bool("once", false, "Check for new errors once, and exit. Fails if a notification could not be sent")
var debug = flag.Bool("debug", false, "Enable debug logging")

var db *sql.DB

var httpClient = &http.Client{}

// TODO: rename last_visited to last_log_date?
// Ensure invariant: a subscription can't be added before the corresponding package has had its last_visited column set.
// Otherwise we have cases where Scan fails (because it can't cast NULL to a string), and also we can end up sending notifications for old errors.
//
//go:embed db/schema.sql
var ddl string

const packagesURL = "https://channels.nixos.org/nixos-unstable/packages.json.br"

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

	ctx := context.Background()

	if *appriseTest {
		if err := sendAppriseTest(); err != nil {
			fatal(err)
		}

		return
	}
	if *appriseDryRun {
		if err := dryRunApprise(ctx, os.Stdout); err != nil {
			fatal(err)
		}

		return
	}

	n, err := setupApprise()
	if err != nil {
		fatal(err)
	}

	if err := setupDB(ctx, fmt.Sprintf("file:%s", *dbPath)); err != nil {
		panic(err)
	}
	defer db.Close()

	if *once {
		if *appriseFollow != "" {
			fetchPackagesJSON(ctx)
		}
		if err := checkErrors(ctx, n); err != nil {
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

	if *appriseFollow != "" {
		fetchPackagesJSON(ctx)
	}
	_ = checkErrors(ctx, n)

	for {
		select {
		case <-updateTicker.C:
			slog.Info("new ticker run")
			_ = checkErrors(ctx, n)
		case <-jsonTicker.C:
			// NOTE: in theory, this could be done in a goroutine, but in practice,
			// the program is idling so often that it's not really necessary.
			if *appriseFollow != "" {
				fetchPackagesJSON(ctx)
			}
		case <-optimizeTicker.C:
			slog.Info("optimizing DB")
			if _, err := db.ExecContext(ctx, "PRAGMA optimize;"); err != nil {
				panic(err)
			}
		}
	}
}

// It returns an error if a notification could not be sent, which it has already logged.
func checkErrors(ctx context.Context, n appriseNotifier) error {
	storeAttrPaths(ctx, *mainURL)
	updateSubs(ctx)
	syncAppriseSubs(ctx)

	return n.flush(ctx)
}

// scrapes the main page, saving package names to db
func storeAttrPaths(ctx context.Context, url string) {
	body, err := makeRequest(ctx, url)
	if err != nil {
		panic(err)
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		panic(err)
	}

	hrefs := htmlquery.Find(doc, "//a/@href")
	slog.Info("storing attr paths", "count", len(hrefs))
	for _, href := range hrefs {
		attrPath := strings.TrimSuffix(htmlquery.InnerText(href), "/")
		if regexes.Ignore().MatchString(attrPath) {
			continue
		}
		if _, err := db.ExecContext(ctx, "INSERT OR IGNORE INTO packages(attr_path) VALUES (?)", attrPath); err != nil {
			fatal(err)
		}
	}
}

// Iterates over subscribed-to packages, and fetches their latest log, printing out whether it contained an error.
// It also updates the packages.last_visited column.
func updateSubs(ctx context.Context) {
	rows, err := db.QueryContext(ctx, "SELECT attr_path FROM subscriptions ORDER BY attr_path")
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

	for _, ap := range aps {
		url := packageURL(ap)
		// TODO: make async
		// TODO: we could sometimes avoid fetching altogether if we passed last_visited
		log, err := h.logFetcher(ctx, url)
		if err != nil {
			if httpErr, ok := err.(*HTTPError); ok {
				if httpErr.StatusCode == http.StatusNotFound {
					slog.Info("non-existent package detected, deleting it and related subscriptions", "attr_path", ap)

					if _, err := db.ExecContext(ctx, "DELETE FROM packages WHERE attr_path = ?", ap); err != nil {
						fatal(err)
					}
				} else {
					slog.Error("http error while updating, skipping", "ap", ap, "status", httpErr.StatusCode)
				}

				continue
			} else if errors.Is(err, errNoLogs) {
				slog.Warn("package has no logs, skipping", "ap", ap)

				continue
			} else {
				panic(err)
			}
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

	body, err := makeRequest(ctx, purl)
	if err != nil {
		return buildLog{}, err
	}

	return buildLog{date: getDate(purl), failed: regexes.Error().Match(body), body: body}, nil
}

var errNoLogs = errors.New("no logs found")

// Given the URL of a package, it returns the URL of the latest log, or errNoLogs if there isn't one.
//
// It does this by parsing the fetched HTML and getting the latest link.
//
// Therefore, it makes 1 HTTP request.
func fetchLatestLogURL(ctx context.Context, url string) (string, error) {
	body, err := makeRequest(ctx, url)
	if err != nil {
		return "", err
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", err
	}

	n := htmlquery.FindOne(doc, "//a[contains(@href, '.log')][last()]/@href")
	if n == nil {
		return "", errNoLogs
	}
	href := htmlquery.InnerText(n)

	return fmt.Sprintf("%s/%s", url, href), nil
}

// Given a URL of a package, it returns the date of the latest log.
func fetchLatestLogDate(ctx context.Context, url string) (string, error) {
	slog.Debug("fetching latest log date", "url", url)
	lurl, err := fetchLatestLogURL(ctx, url)
	if err != nil {
		return "", err
	}

	return getDate(lurl), nil
}
