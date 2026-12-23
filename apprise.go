package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"os"
	"strings"
	"syscall"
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

// appriseNotifier sends all failures found in a run as one message.
//
// Failures are queued in the DB until they have been sent, so that they are not lost when sending fails.
type appriseNotifier struct {
	send func(title, body string) error
	// How long to collect failures before sending them.
	digest time.Duration
}

func queueFailure(ctx context.Context, f failure) {
	if _, err := db.ExecContext(ctx, `
    INSERT OR IGNORE INTO apprise_queue(attr_path, log_date, url, version, excerpt, queued_at)
    VALUES (?, ?, ?, ?, ?, ?)`, f.attrPath, f.date, f.url, f.version, f.excerpt, time.Now().Unix()); err != nil {
		fatal(err)
	}
}

// If sending fails, the queue is left as is, to be retried on the next run.
func (n appriseNotifier) flush(ctx context.Context) error {
	fs, oldest, err := queuedFailures(ctx)
	if err != nil {
		fatal(err)
	}
	if len(fs) == 0 {
		return nil
	}

	// Runs are not exactly spaced, so round to the nearest one. Otherwise a digest might be late by a whole run.
	slack := *checkErrorsTickerOpt / 2
	if *once {
		// The time between runs is not known.
		slack = n.digest / 10
	}
	if age := time.Since(oldest); age < n.digest-slack {
		slog.Info("collecting failures for digest", "failures", len(fs), "age", age)

		return nil
	}

	title, body := formatFailures(fs)
	if err := n.send(title, body); err != nil {
		return fmt.Errorf("could not send notification about %d failures, will retry on next run: %w", len(fs), err)
	}

	// Others might have been added in the meantime.
	for _, f := range fs[:min(len(fs), maxFailuresPerMessage)] {
		if _, err := db.ExecContext(ctx, "DELETE FROM apprise_queue WHERE attr_path = ? AND log_date = ?", f.attrPath, f.date); err != nil {
			fatal(err)
		}
	}

	return nil
}

// queuedFailures also returns when the oldest one was queued.
func queuedFailures(ctx context.Context) (fs []failure, oldest time.Time, err error) {
	rows, err := db.QueryContext(ctx, "SELECT attr_path, log_date, url, version, excerpt, queued_at FROM apprise_queue ORDER BY attr_path, log_date")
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

// Failures beyond this are left for the next message.
const maxFailuresPerMessage = 50

// formatFailures describes the first failures, up to maxFailuresPerMessage.
//
// The excerpts are quoted, so that a log cannot fake another failure.
func formatFailures(fs []failure) (title, body string) {
	if len(fs) == 1 {
		title = fmt.Sprintf("nixpkgs-update failed for %s", fs[0].attrPath)
	} else {
		title = fmt.Sprintf("nixpkgs-update: %d failures", len(fs))
	}

	var b strings.Builder
	for i, f := range fs[:min(len(fs), maxFailuresPerMessage)] {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "Package: %s\nVersion: %s\nLog: %s\n", f.attrPath, cmp.Or(f.version, "unknown"), f.url)
		if f.excerpt != "" {
			fmt.Fprintf(&b, "\n> %s\n", strings.ReplaceAll(f.excerpt, "\n", "\n> "))
		}
	}
	if more := len(fs) - maxFailuresPerMessage; more > 0 {
		fmt.Fprintf(&b, "\n\nand %d more, in the next message\n", more)
	}

	return title, b.String()
}

// syncAppriseSubs makes the subscriptions match the configuration.
//
// New subscriptions start from the latest log, so failures that predate them are not sent.
func syncAppriseSubs(ctx context.Context) error {
	var errs []error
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
			errs = append(errs, fmt.Errorf("no packages found for maintainer %s", *appriseFollow))
		} else {
			unsubscribeAppriseExcept(ctx, append(mps, aps...))
		}
		aps = append(aps, mps...)
	} else {
		unsubscribeAppriseExcept(ctx, aps)
	}

	for _, ap := range aps {
		if listed, err := isListed(ctx, ap); err != nil {
			fatal(err)
		} else if !listed {
			errs = append(errs, fmt.Errorf("unknown package: %s", ap))

			continue
		}
		if exists, err := isSubscribed(ctx, ap); err != nil {
			fatal(err)
		} else if exists {
			continue
		}

		if err := subscribe(ctx, ap); err != nil {
			errs = append(errs, fmt.Errorf("subscribing to %s: %w", ap, err))

			continue
		}

		slog.Info("added sub", "ap", ap)
	}

	return errors.Join(errs...)
}

func unsubscribeAppriseExcept(ctx context.Context, aps []string) {
	var args []any
	for _, ap := range aps {
		args = append(args, ap)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(aps)), ",")

	// What is queued is still sent: a package can also be missing from the log site or packages.json for only one run.
	if _, err := db.ExecContext(ctx, fmt.Sprintf("DELETE FROM subscriptions WHERE attr_path NOT IN (%s)", placeholders), args...); err != nil {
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
			return redactAppriseError(err)
		}
		slog.Info("sent notification", "title", title)

		return nil
	}, nil
}

// redactAppriseError replaces an error returned by apprise with one that cannot contain credentials.
//
// The original always contains the URL, and might contain what the server
// says, which could repeat the credentials in any encoding.
func redactAppriseError(err error) error {
	if e, ok := errors.AsType[*textproto.Error](err); ok {
		return fmt.Errorf("the mail server replied with status %d", e.Code)
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return errors.New("the certificate of the server is not valid")
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return errors.New("the name of the server could not be resolved")
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno
	}
	if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
		return errors.New("the connection timed out")
	}
	if e, ok := errors.AsType[*apprise.TargetError](err); ok {
		switch msg := e.Err.Error(); msg {
		case "invalid from email", "missing smtp host", "missing targets", "server does not support STARTTLS":
			return errors.New(msg)
		}
	}

	return errors.New("details withheld because they might contain credentials")
}

func setupApprise() (n appriseNotifier, err error) {
	rawURL, err := readAppriseURL()
	if err != nil {
		return n, err
	}
	if rawURL == "" {
		return n, fmt.Errorf("no Apprise URL: set -apprise.url-file or %s", appriseURLEnvVar)
	}
	if *appriseFollow == "" && *apprisePackages == "" && !*appriseTest {
		return n, errors.New("no packages to send notifications for: set -apprise.follow or -apprise.packages")
	}

	send, err := newAppriseSender(rawURL)
	if err != nil {
		return n, err
	}

	return appriseNotifier{send: send, digest: *appriseDigest}, nil
}

func sendAppriseTest() error {
	n, err := setupApprise()
	if err != nil {
		return err
	}

	return n.send("nixpkgs-update-notifier test", "Notifications from nixpkgs-update-notifier are working.")
}

// dryRunApprise writes the notification for all packages that are currently failing to w.
func dryRunApprise(ctx context.Context, w io.Writer) error {
	if *appriseFollow == "" && *apprisePackages == "" {
		return errors.New("no packages to check: set -apprise.follow or -apprise.packages")
	}

	if err := setupDB(ctx, ":memory:"); err != nil {
		return err
	}
	defer db.Close()

	// Older than any log, so that the latest one counts as new.
	h.dateFetcher = func(context.Context, string) (string, error) { return "", nil }

	sent := false
	n := appriseNotifier{send: func(title, body string) error {
		sent = true
		_, err := fmt.Fprintf(w, "Subject: %s\n\n%s", title, body)
		return err
	}}

	if err := errors.Join(fetchFollowed(ctx), checkErrors(ctx, n)); err != nil {
		return err
	}
	// Print the messages that later runs would send, too.
	for {
		fs, _, err := queuedFailures(ctx)
		if err != nil {
			return err
		}
		if len(fs) == 0 {
			break
		}
		fmt.Fprintln(w)
		if err := n.flush(ctx); err != nil {
			return err
		}
	}

	if !sent {
		fmt.Fprintln(w, "No failures")
	}

	return nil
}
