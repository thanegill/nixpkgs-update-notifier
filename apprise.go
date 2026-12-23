package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/asymmetric/nixpkgs-update-notifier/regexes"
	"github.com/unraid/apprise-go"
)

var appriseURLFile = flag.String("apprise.url-file", "", "File with the Apprise URL to send notifications to (default: read from the environment variable "+appriseURLEnvVar+")")
var appriseFollow = flag.String("apprise.follow", "", "GitHub handle of the maintainer whose packages to send Apprise notifications for")
var apprisePackages = flag.String("apprise.packages", "", "Comma-separated list of additional packages to send Apprise notifications for")
var appriseDigest = flag.Duration("apprise.digest", 0, "Collect failures for this long before sending them as one Apprise notification, e.g. 168h (default: send after each check for errors)")
var appriseDryRun = flag.Bool("apprise.dry-run", false, "Print a notification for all packages that are currently failing instead of sending it, and exit. Ignores the DB")
var appriseTest = flag.Bool("apprise.test", false, "Send a test notification to the Apprise URL, and exit")

const appriseURLEnvVar = "NIXPKGS_UPDATE_NOTIFIER_APPRISE_URL"

// Stands in for the room and the sender in the subscriptions table. Matrix room IDs start with "!".
const appriseRoomID = "apprise"

// appriseNotifier sends all failures found in a run as one message.
//
// Failures are queued in the DB until they have been sent, so that they are not lost when sending fails.
type appriseNotifier struct {
	send func(title, body string) error
	// How long to collect failures before sending them.
	digest time.Duration
}

func (appriseNotifier) notify(ctx context.Context, f failure) {
	if exists, err := checkIfSubExists(ctx, f.attrPath, appriseRoomID); err != nil {
		fatal(err)
	} else if !exists {
		return
	}

	if _, err := clients.db.ExecContext(ctx, `
    INSERT OR IGNORE INTO apprise_queue(attr_path, log_date, url, version, excerpt, queued_at)
    VALUES (?, ?, ?, ?, ?, ?)`, f.attrPath, f.date, f.url, f.version, f.excerpt, time.Now().Unix()); err != nil {
		fatal(err)
	}
}

// If sending fails, the queue is left as is, to be retried on the next run.
func (n appriseNotifier) flush(ctx context.Context) {
	fs, oldest, err := queuedFailures(ctx)
	if err != nil {
		fatal(err)
	}
	if len(fs) == 0 {
		return
	}

	// Runs are not exactly spaced, so round to the nearest one. Otherwise a digest might be late by a whole run.
	if age := time.Since(oldest); age < n.digest-*checkErrorsTickerOpt/2 {
		slog.Info("collecting failures for digest", "failures", len(fs), "age", age)

		return
	}

	title, body := formatFailures(fs)
	if err := n.send(title, body); err != nil {
		slog.Error("could not send notification, will retry on next run", "failures", len(fs), "err", err)

		return
	}

	if _, err := clients.db.ExecContext(ctx, "DELETE FROM apprise_queue"); err != nil {
		fatal(err)
	}
}

// queuedFailures also returns when the oldest one was queued.
func queuedFailures(ctx context.Context) (fs []failure, oldest time.Time, err error) {
	rows, err := clients.db.QueryContext(ctx, "SELECT attr_path, log_date, url, version, excerpt, queued_at FROM apprise_queue ORDER BY attr_path, log_date")
	if err != nil {
		return nil, oldest, err
	}
	defer rows.Close()

	for rows.Next() {
		var f failure
		var queuedAt int64
		if err := rows.Scan(&f.attrPath, &f.date, &f.url, &f.version, &f.excerpt, &queuedAt); err != nil {
			return nil, oldest, err
		}
		fs = append(fs, f)
		if t := time.Unix(queuedAt, 0); oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}

	return fs, oldest, rows.Err()
}

func formatFailures(fs []failure) (title, body string) {
	if len(fs) == 1 {
		title = fmt.Sprintf("nixpkgs-update failed for %s", fs[0].attrPath)
	} else {
		title = fmt.Sprintf("nixpkgs-update: %d failures", len(fs))
	}

	var b strings.Builder
	for i, f := range fs {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "Package: %s\nVersion: %s\nLog: %s\n\n%s\n", f.attrPath, cmp.Or(f.version, "unknown"), f.url, f.excerpt)
	}

	return title, b.String()
}

// syncAppriseSubs makes the Apprise subscriptions match the configuration.
//
// Like all subscriptions, new ones start from the latest log, so failures that predate them are not sent.
func syncAppriseSubs(ctx context.Context) {
	var aps []string
	for ap := range strings.SplitSeq(*apprisePackages, ",") {
		if ap = strings.TrimSpace(ap); ap != "" {
			aps = append(aps, regexes.NormalizeAttrPath(ap))
		}
	}

	if *appriseFollow != "" {
		mps, err := findPackagesForHandle(ctx, *appriseFollow)
		if err != nil {
			fatal(err)
		}
		if len(mps) == 0 {
			// Keep the existing subscriptions: subscribing again later would skip the failures in between.
			slog.Warn("no packages found for maintainer", "handle", *appriseFollow)
		} else {
			unsubscribeAppriseExcept(ctx, append(mps, aps...))
		}
		aps = append(aps, mps...)
	} else {
		unsubscribeAppriseExcept(ctx, aps)
	}

	for _, ap := range aps {
		err := subscribe(ctx, ap, appriseRoomID, appriseRoomID)
		if _, exists := errors.AsType[existingSubscriptionError](err); exists {
			continue
		} else if err != nil {
			slog.Warn("could not subscribe to package", "ap", ap, "err", err)

			continue
		}

		slog.Info("added sub", "ap", ap, "sender", appriseRoomID)
	}
}

func unsubscribeAppriseExcept(ctx context.Context, aps []string) {
	args := []any{appriseRoomID}
	for _, ap := range aps {
		args = append(args, ap)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(aps)), ",")

	if _, err := clients.db.ExecContext(ctx, fmt.Sprintf("DELETE FROM subscriptions WHERE roomid = ? AND attr_path NOT IN (%s)", placeholders), args...); err != nil {
		fatal(err)
	}
}

// readAppriseURL returns "" if no URL is configured.
func readAppriseURL() (string, error) {
	if *appriseURLFile == "" {
		return strings.TrimSpace(os.Getenv(appriseURLEnvVar)), nil
	}

	content, err := os.ReadFile(*appriseURLFile)
	if err != nil {
		return "", err
	}
	if len(strings.TrimSpace(string(content))) == 0 {
		return "", fmt.Errorf("%s is empty", *appriseURLFile)
	}

	return strings.TrimSpace(string(content)), nil
}

// newAppriseSender returns a function that sends a plain text message to an Apprise URL.
//
// The URL contains credentials, so it must not end up in any error.
func newAppriseSender(rawURL string) (func(title, body string) error, error) {
	// apprise splits at the first "@", which would make a part of the password end up in the host name.
	_, rest, _ := strings.Cut(rawURL, "://")
	authority, _, _ := strings.Cut(rest, "/")
	authority, _, _ = strings.Cut(authority, "?")
	if strings.Count(authority, "@") > 1 {
		return nil, errors.New(`invalid Apprise URL: write "@" as "%40" in the user name and password`)
	}

	client := apprise.New()
	if err := client.Add(rawURL); err != nil {
		return nil, errors.New("invalid Apprise URL, or unsupported service")
	}

	return func(title, body string) error {
		err := client.Send(body, apprise.WithTitle(title), apprise.WithNotifyType(apprise.NotifyFailure))
		if err != nil {
			return redactAppriseError(err, rawURL)
		}
		slog.Info("sent notification", "title", title)

		return nil
	}, nil
}

// redactAppriseError removes credentials from an error returned by apprise.
//
// It always contains the URL. Apart from that, the ones for email are only
// known to contain what the SMTP server says. Other services have their
// credentials all over the URL, and might repeat any part of it.
func redactAppriseError(err error, rawURL string) error {
	withheld := errors.New("sending failed, details withheld because they might contain credentials")

	targetErr, ok := errors.AsType[*apprise.TargetError](err)
	if !ok {
		return withheld
	}
	u, parseErr := url.Parse(rawURL)
	if parseErr != nil || (u.Scheme != "mailto" && u.Scheme != "mailtos") {
		return withheld
	}

	msg := targetErr.Err.Error()
	if password, _ := u.User.Password(); password != "" {
		// Server replies are quoted, which escapes some characters.
		quoted := strings.Trim(strconv.Quote(password), `"`)
		for _, s := range []string{quoted, password, url.QueryEscape(password)} {
			msg = strings.ReplaceAll(msg, s, "***")
		}
	}

	return errors.New(msg)
}

// setupApprise returns nil if Apprise is not configured.
func setupApprise() (notifier, error) {
	rawURL, err := readAppriseURL()
	if err != nil {
		return nil, err
	}

	hasPackages := *appriseFollow != "" || *apprisePackages != ""
	if rawURL == "" {
		if hasPackages || *appriseTest {
			return nil, fmt.Errorf("no Apprise URL: set -apprise.url-file or %s", appriseURLEnvVar)
		}

		return nil, nil
	}
	if !hasPackages && !*appriseTest {
		return nil, errors.New("no packages to send Apprise notifications for: set -apprise.follow or -apprise.packages")
	}

	send, err := newAppriseSender(rawURL)
	if err != nil {
		return nil, err
	}

	return appriseNotifier{send: send, digest: *appriseDigest}, nil
}

func sendAppriseTest() error {
	n, err := setupApprise()
	if err != nil {
		return err
	}

	return n.(appriseNotifier).send("nixpkgs-update-notifier test", "Notifications from nixpkgs-update-notifier are working.")
}

// dryRunApprise writes the notification for all packages that are currently failing to w.
func dryRunApprise(ctx context.Context, w io.Writer) error {
	if *appriseFollow == "" && *apprisePackages == "" {
		return errors.New("no packages to check: set -apprise.follow or -apprise.packages")
	}

	if err := setupDB(ctx, ":memory:"); err != nil {
		return err
	}
	defer clients.db.Close()

	// Older than any log, so that the latest one counts as new.
	h.dateFetcher = func(context.Context, string) (string, error) { return "", nil }

	sent := false
	notifiers = []notifier{appriseNotifier{send: func(title, body string) error {
		sent = true
		_, err := fmt.Fprintf(w, "Subject: %s\n\n%s", title, body)
		return err
	}}}

	storeAttrPaths(ctx, *mainURL)
	if *appriseFollow != "" {
		fetchPackagesJSON(ctx)
	}
	syncAppriseSubs(ctx)
	updateSubs(ctx)
	flushNotifiers(ctx)

	if !sent {
		fmt.Fprintln(w, "No failures")
	}

	return nil
}
