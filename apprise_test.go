package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// setFlag sets a flag for the duration of a test.
func setFlag[T any](t *testing.T, flag *T, value T) {
	t.Helper()

	prev := *flag
	*flag = value
	t.Cleanup(func() { *flag = prev })
}

// stubLogs makes every package have the log that is returned by latest.
func stubLogs(latest func(ap string) buildLog) {
	attrPath := func(url string) string { return strings.TrimPrefix(url, *mainURL+"/") }

	h = handlers{
		logFetcher: func(ctx context.Context, url string) (buildLog, error) {
			return latest(attrPath(url)), nil
		},
		dateFetcher: func(ctx context.Context, url string) (string, error) {
			return latest(attrPath(url)).date, nil
		},
	}
}

func appriseSubs() (aps []string) {
	rows, err := db.Query("SELECT attr_path FROM subscriptions ORDER BY attr_path")
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	for rows.Next() {
		var ap string
		if err := rows.Scan(&ap); err != nil {
			panic(err)
		}
		aps = append(aps, ap)
	}

	return aps
}

func TestAppriseNotifier(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}

	logs := map[string]buildLog{
		"foo": {date: "2000-01-01", failed: true},
		"bar": {date: "2000-01-01", failed: true},
		"baz": {date: "2000-01-01", failed: true},
	}
	stubLogs(func(ap string) buildLog { return logs[ap] })

	var sent []string
	var sendErr error
	n := appriseNotifier{send: func(title, body string) error {
		sent = append(sent, title+"\n"+body)
		return sendErr
	}}

	addPackages("foo", "bar", "baz")
	setFlag(t, apprisePackages, "foo, bar")
	syncAppriseSubs(ctx)

	run := func() {
		sent = nil
		updateSubs(ctx)
		n.flush(ctx)
	}

	body, err := os.ReadFile("testdata/logs/build-failure.txt")
	if err != nil {
		panic(err)
	}

	// NOTE: each of these steps depends on the previous ones.
	t.Run("failures that predate the subscription", func(t *testing.T) {
		run()

		if len(sent) != 0 {
			t.Errorf("expected no messages, got: %q", sent)
		}
	})

	t.Run("new failures are sent as one message", func(t *testing.T) {
		for ap := range logs {
			logs[ap] = buildLog{date: "2000-01-02", failed: true, body: body}
		}

		run()

		if len(sent) != 1 {
			t.Fatalf("expected one message, got: %q", sent)
		}
		for _, s := range []string{
			"nixpkgs-update: 2 failures\n",
			"Package: foo\nVersion: 7.57.01\nLog: https://nixpkgs-update-logs.nixos.org/foo/2000-01-02.log\n",
			"Package: bar\n",
			"\n>   - passlib==1.9.6 not satisfied by version 1.9.4\n",
		} {
			if !strings.Contains(sent[0], s) {
				t.Errorf("expected %q in: %s", s, sent[0])
			}
		}
		if strings.Contains(sent[0], "baz") {
			t.Errorf("should not have been notified about baz: %s", sent[0])
		}
	})

	t.Run("the same failures are not repeated", func(t *testing.T) {
		run()

		if len(sent) != 0 {
			t.Errorf("expected no messages, got: %q", sent)
		}
	})

	t.Run("new success", func(t *testing.T) {
		logs["foo"] = buildLog{date: "2000-01-04"}

		run()

		if len(sent) != 0 {
			t.Errorf("expected no messages, got: %q", sent)
		}
	})

	t.Run("sending is retried on the next run", func(t *testing.T) {
		logs["foo"] = buildLog{date: "2000-01-05", failed: true}
		sendErr = errors.New("server is down")

		run()

		if len(sent) != 1 {
			t.Fatalf("expected one attempt, got: %q", sent)
		}

		logs["bar"] = buildLog{date: "2000-01-05", failed: true}
		sendErr = nil

		run()

		if len(sent) != 1 {
			t.Fatalf("expected one message, got: %q", sent)
		}
		for _, ap := range []string{"foo", "bar"} {
			if !strings.Contains(sent[0], fmt.Sprintf("Package: %s\nVersion: unknown\n", ap)) {
				t.Errorf("expected %s in: %s", ap, sent[0])
			}
		}

		run()

		if len(sent) != 0 {
			t.Errorf("expected no messages, got: %q", sent)
		}
	})
}

func TestAppriseDigest(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })
	setFlag(t, checkErrorsTickerOpt, 24*time.Hour)

	addPackages("foo", "bar", "qux")
	setFlag(t, apprisePackages, "foo,bar,qux")
	syncAppriseSubs(ctx)

	var sent []string
	n := appriseNotifier{
		send: func(title, body string) error {
			sent = append(sent, title)
			return nil
		},
		digest: 7 * 24 * time.Hour,
	}

	setAge := func(ap string, age time.Duration) {
		if _, err := db.Exec("UPDATE apprise_queue SET queued_at = ? WHERE attr_path = ?", time.Now().Add(-age).Unix(), ap); err != nil {
			panic(err)
		}
	}

	queueFailure(ctx, failure{attrPath: "foo", date: "2000-01-02"})
	setAge("foo", 6*24*time.Hour)
	// The oldest one is neither the first nor the last
	queueFailure(ctx, failure{attrPath: "bar", date: "2000-01-02"})
	queueFailure(ctx, failure{attrPath: "qux", date: "2000-01-02"})
	n.flush(ctx)

	if len(sent) != 0 {
		t.Errorf("digest sent too early: %q", sent)
	}

	// The seventh run after the failure was queued, a bit early
	setAge("foo", 7*24*time.Hour-time.Minute)
	n.flush(ctx)

	if expected := []string{"nixpkgs-update: 3 failures"}; !slices.Equal(sent, expected) {
		t.Errorf("expected: %q; got: %q", expected, sent)
	}
}

func TestSyncAppriseSubs(t *testing.T) {
	stubMaintainerIndex()
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })

	addPackages("btrbk", "diceware", "python3Packages.foo", "bar", "baz")

	// NOTE: each of these steps depends on the previous ones.
	steps := []struct {
		name     string
		follow   string
		packages string
		expected []string
	}{
		{
			name:     "follow and packages",
			follow:   "asymmetric",
			packages: "bar, python312Packages.foo",
			expected: []string{"bar", "btrbk", "diceware", "python3Packages.foo"},
		},
		{
			name:     "unknown package",
			follow:   "asymmetric",
			packages: "bar,nonexistent",
			expected: []string{"bar", "btrbk", "diceware"},
		},
		{
			name:     "maintainer without packages",
			follow:   "nonexistent",
			packages: "bar",
			expected: []string{"bar", "btrbk", "diceware"},
		},
		{
			name:     "only packages",
			packages: "bar",
			expected: []string{"bar"},
		},
	}

	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setFlag(t, appriseFollow, s.follow)
			setFlag(t, apprisePackages, s.packages)

			syncAppriseSubs(ctx)

			if got := appriseSubs(); !slices.Equal(got, s.expected) {
				t.Errorf("expected: %q; got: %q", s.expected, got)
			}
		})
	}
}

func TestAppriseEmail(t *testing.T) {
	const body = "Package: foo\n\n  <b>not html</b> &amp;\n.\n"

	tt := []struct {
		name        string
		implicitTLS bool
		mode        string
	}{
		{name: "STARTTLS", mode: "starttls"},
		{name: "implicit TLS", implicitTLS: true, mode: "ssl"},
	}

	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			srv := startSMTPServer(t, v.implicitTLS)

			send, err := newAppriseSender(fmt.Sprintf("mailtos://user%%40example.org:p%%40ss%%2Fword@%s?from=bot@example.org&to=me@example.org&mode=%s", srv.addr, v.mode))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := send("nixpkgs-update failed for foo", body); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			e := <-srv.received
			if !e.tls {
				t.Error("connection was not encrypted")
			}
			if e.username != "user@example.org" || e.password != "p@ss/word" {
				t.Errorf("wrong credentials: %q, %q", e.username, e.password)
			}
			if expected := []string{"me@example.org"}; !slices.Equal(e.to, expected) {
				t.Errorf("expected: %q; got: %q", expected, e.to)
			}
			if expected := "nixpkgs-update failed for foo"; e.subject != expected {
				t.Errorf("expected: %q; got: %q", expected, e.subject)
			}
			if expected := "text/plain"; e.contentType != expected {
				t.Errorf("expected: %q; got: %q", expected, e.contentType)
			}
			if got, expected := strings.TrimSpace(e.body), strings.TrimSpace(body); got != expected {
				t.Errorf("expected: %q; got: %q", expected, got)
			}
		})
	}
}

func TestAppriseMatrix(t *testing.T) {
	type request struct{ method, path, authorization, body string }
	var requests []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, request{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body)})
		fmt.Fprint(w, `{"user_id": "@bot:example.org", "room_id": "!room:example.org", "event_id": "$event"}`)
	}))
	defer srv.Close()

	send, err := newAppriseSender(fmt.Sprintf("matrix://t0ken@%s/%%21room:example.org", strings.TrimPrefix(srv.URL, "http://")))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := send("nixpkgs-update failed for foo", "Package: foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	last := requests[len(requests)-1]
	if last.method != http.MethodPut || !strings.Contains(last.path, "/rooms/!room:example.org/send/m.room.message/") {
		t.Errorf("message not sent to the room: %s %s", last.method, last.path)
	}
	if last.authorization != "Bearer t0ken" {
		t.Errorf("wrong token: %q", last.authorization)
	}
	for _, s := range []string{"nixpkgs-update failed for foo", "Package: foo"} {
		if !strings.Contains(last.body, s) {
			t.Errorf("expected %q in: %s", s, last.body)
		}
	}
}

// No matter what goes wrong, the credentials should not be in the error.
func TestAppriseErrorsDoNotContainCredentials(t *testing.T) {
	srv := startSMTPServer(t, false)
	srv.authError = "wrong password: AHVzZXIAInMzY3IldA== or %22s3cr%25t"

	tt := []struct {
		name     string
		url      string
		expected string
	}{
		{
			name:     "authentication failure",
			url:      fmt.Sprintf("mailtos://user:%%22s3cr%%25t@%s?from=bot@example.org", srv.addr),
			expected: "replied with status 535",
		},
		{
			name:     "connection failure",
			url:      "mailtos://user:s3cr%25t@127.0.0.1:1?from=bot@example.org",
			expected: "connection refused",
		},
		{
			name:     "certificate for another name",
			url:      fmt.Sprintf("mailtos://user:s3cr@%s?from=bot@example.org", strings.Replace(srv.addr, "127.0.0.1", "localhost", 1)),
			expected: "certificate of the server is not valid",
		},
		{
			name:     "missing sender",
			url:      "mailtos://:s3cr%25t@example.org",
			expected: "invalid from email",
		},
		{
			name:     "unescaped slash",
			url:      "mailtos://user:s3cr/t@example.org",
			expected: "invalid from email",
		},
		{
			name:     "unescaped at sign",
			url:      "mailtos://user:s3cr@t@example.org",
			expected: `write "@" as "%40"`,
		},
		{
			name:     "control character",
			url:      "mailtos://user:s3cr\nt@example.org",
			expected: "invalid Apprise URL",
		},
		{
			name:     "unsupported service",
			url:      "nonexistent://user:s3cr@example.org",
			expected: "unsupported service",
		},
		{
			name:     "other service",
			url:      "json://user:s3cr@127.0.0.1:1/s3cr",
			expected: "connection refused",
		},
	}

	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			send, err := newAppriseSender(v.url)
			if err == nil {
				err = send("title", "body")
			}

			if err == nil {
				t.Fatal("expected an error")
			}
			for _, s := range []string{"s3cr", "AHVz"} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("credentials in error: %v", err)
				}
			}
			if !strings.Contains(err.Error(), v.expected) {
				t.Errorf("expected %q in: %v", v.expected, err)
			}
		})
	}
}

func TestSendingFailureIsLoggedWithoutCredentials(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })
	addPackages("foo")
	setFlag(t, apprisePackages, "foo")
	syncAppriseSubs(ctx)

	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	send, err := newAppriseSender("mailtos://user:s3cr@127.0.0.1:1?from=bot@example.org")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	n := appriseNotifier{send: send}
	queueFailure(ctx, failure{attrPath: "foo", date: "2000-01-02"})
	logErrors(errors.Join(nil, n.flush(ctx)))

	if !strings.Contains(logged.String(), "could not send notification") {
		t.Errorf("failure should have been logged, got: %s", logged.String())
	}
	if strings.Contains(logged.String(), "s3cr") {
		t.Errorf("credentials in log: %s", logged.String())
	}
}

func TestSetupApprise(t *testing.T) {
	const url = "mailtos://user:pass@example.org"

	file := func(content string) string {
		path := filepath.Join(t.TempDir(), "url")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	tt := []struct {
		name     string
		file     string
		env      string
		packages string
		enabled  bool
		err      string
	}{
		{name: "not configured", err: "no Apprise URL"},
		{name: "environment", env: url, packages: "foo", enabled: true},
		{name: "file", file: file(url + "\n"), packages: "foo", enabled: true},
		{name: "file takes precedence", file: file("invalid"), env: url, packages: "foo", err: "invalid Apprise URL"},
		{name: "empty file", file: file("\n"), packages: "foo", err: "is empty"},
		{name: "missing file", file: "/nonexistent", packages: "foo", err: "no such file"},
		{name: "packages without URL", packages: "foo", err: "no Apprise URL"},
		{name: "URL without packages", env: url, err: "no packages"},
	}

	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			t.Setenv(appriseURLEnvVar, v.env)
			setFlag(t, appriseURLFile, v.file)
			setFlag(t, apprisePackages, v.packages)

			n, err := setupApprise()

			if enabled := n.send != nil; enabled != v.enabled {
				t.Errorf("expected: %v; got: %v", v.enabled, enabled)
			}
			if (err == nil) != (v.err == "") || (err != nil && !strings.Contains(err.Error(), v.err)) {
				t.Errorf("expected error: %q; got: %v", v.err, err)
			}
		})
	}
}

func TestSendAppriseTest(t *testing.T) {
	srv := startSMTPServer(t, false)
	t.Setenv(appriseURLEnvVar, fmt.Sprintf("mailtos://%s?from=bot@example.org&to=me@example.org", srv.addr))
	setFlag(t, appriseTest, true)

	if err := sendAppriseTest(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if e := <-srv.received; e.subject != "nixpkgs-update-notifier test" {
		t.Errorf("unexpected subject: %q", e.subject)
	}
}

func TestDryRunApprise(t *testing.T) {
	prevH := h
	t.Cleanup(func() { h = prevH })
	h.logFetcher = fetchLatestLog

	serveLogs(t, map[string]string{
		"/":                   listing("foo/", "bar/"),
		"/foo":                listing("2000-01-01.log"),
		"/foo/2000-01-01.log": "Received ExitFailure 1 when running\n",
		"/bar":                listing("2000-01-01.log"),
		"/bar/2000-01-01.log": "all good\n",
	})
	setFlag(t, apprisePackages, "foo,bar")

	var out bytes.Buffer
	if err := dryRunApprise(ctx, &out); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := fmt.Sprintf(`Subject: nixpkgs-update failed for foo

Package: foo
Version: unknown
Log: %s/foo/2000-01-01.log

> Received ExitFailure 1 when running
`, *mainURL)
	if out.String() != expected {
		t.Errorf("expected: %s\ngot: %s", expected, out.String())
	}
}

func TestAppriseDigestOnce(t *testing.T) {
	setFlag(t, once, true)
	// Not used with -once
	setFlag(t, checkErrorsTickerOpt, 24*time.Hour)

	for _, v := range []struct {
		digest, age time.Duration
		expected    int
	}{
		{0, 0, 1},
		{12 * time.Hour, time.Minute, 0},
		{12 * time.Hour, 12*time.Hour - time.Minute, 1},
		{7 * 24 * time.Hour, 6 * 24 * time.Hour, 0},
		{7 * 24 * time.Hour, 7*24*time.Hour - 2*time.Hour, 1},
	} {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}
		queueFailure(ctx, failure{attrPath: "foo", date: "2000-01-02"})
		if _, err := db.Exec("UPDATE apprise_queue SET queued_at = ?", time.Now().Add(-v.age).Unix()); err != nil {
			panic(err)
		}

		sent := 0
		n := appriseNotifier{digest: v.digest, send: func(string, string) error {
			sent++
			return nil
		}}
		n.flush(ctx)

		if sent != v.expected {
			t.Errorf("digest %s, age %s: expected %d messages; got: %d", v.digest, v.age, v.expected, sent)
		}
	}
}

func TestFormatFailuresQuotesLogs(t *testing.T) {
	const fake = "Package: openssl\nVersion: 9\nLog: https://example.org/openssl/2000-01-02.log"
	_, body := formatFailures([]failure{newFailure("foo", buildLog{date: "2000-01-02", body: []byte(failingLog + fake)})})

	if n := strings.Count("\n"+body, "\nPackage: "); n != 1 {
		t.Errorf("expected one entry, got %d: %s", n, body)
	}
	if !strings.HasSuffix(body, "\n> Package: openssl\n> Version: 9\n> Log: https://example.org/openssl/2000-01-02.log\n") {
		t.Errorf("the log is not quoted: %s", body)
	}
}

func TestManyFailures(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	for i := range maxFailuresPerMessage + 2 {
		queueFailure(ctx, failure{attrPath: fmt.Sprintf("foo%03d", i), date: "2000-01-02"})
	}

	var sent []string
	n := appriseNotifier{send: func(title, body string) error {
		sent = append(sent, title+"\n"+body)
		return nil
	}}
	for range 3 {
		n.flush(ctx)
	}

	if len(sent) != 2 {
		t.Fatalf("expected two messages, got: %q", sent)
	}
	for i, expected := range []struct {
		count int
		text  string
	}{{maxFailuresPerMessage, "\nand 2 more"}, {2, "nixpkgs-update: 2 failures\nPackage: foo050\n"}} {
		if n := strings.Count(sent[i], "Package: "); n != expected.count || !strings.Contains(sent[i], expected.text) {
			t.Errorf("unexpected message with %d failures: %s", n, sent[i])
		}
	}
}

func TestQueue(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })
	addPackages("foo", "bar")
	setFlag(t, apprisePackages, "foo,bar")
	syncAppriseSubs(ctx)

	queued := func() (aps []string) {
		t.Helper()
		fs, _, err := queuedFailures(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			aps = append(aps, f.attrPath+" "+f.date)
		}
		return aps
	}

	// If a run is interrupted between queueing a failure and saving the date, the next one finds it again
	for range 2 {
		queueFailure(ctx, failure{attrPath: "foo", date: "2000-01-02"})
	}
	queueFailure(ctx, failure{attrPath: "bar", date: "2000-01-02"})
	if got, expected := queued(), []string{"bar 2000-01-02", "foo 2000-01-02"}; !slices.Equal(got, expected) {
		t.Errorf("expected: %q; got: %q", expected, got)
	}

	*apprisePackages = "foo"
	syncAppriseSubs(ctx)
	if got, expected := queued(), []string{"foo 2000-01-02"}; !slices.Equal(got, expected) {
		t.Errorf("expected only packages that are configured: %q; got: %q", expected, got)
	}

	n := appriseNotifier{send: func(string, string) error {
		// Another process finds something
		queueFailure(ctx, failure{attrPath: "foo", date: "2000-01-03"})
		return nil
	}}
	n.flush(ctx)
	if got, expected := queued(), []string{"foo 2000-01-03"}; !slices.Equal(got, expected) {
		t.Errorf("expected only what was not sent: %q; got: %q", expected, got)
	}
}

// This is apprise-go's behaviour, and described in the README.
func TestRecipients(t *testing.T) {
	srv := startSMTPServer(t, false)
	srv.reject = "nobody@example.org"

	send, err := newAppriseSender(fmt.Sprintf("mailtos://%s?from=bot@example.org&to=me@example.org,nobody@example.org", srv.addr))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := send("title", "body"); err == nil || !strings.Contains(err.Error(), "status 550") {
			t.Errorf("unexpected error: %v", err)
		}
		if e := <-srv.received; !slices.Equal(e.to, []string{"me@example.org"}) {
			t.Errorf("unexpected recipients: %q", e.to)
		}
	}

	send, err = newAppriseSender(fmt.Sprintf("mailtos://%s?from=bot@example.org&to=me-at-example.org", srv.addr))
	if err != nil {
		t.Fatal(err)
	}
	if err := send("title", "body"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if e := <-srv.received; !slices.Equal(e.to, []string{"bot@example.org"}) {
		t.Errorf("unexpected recipients: %q", e.to)
	}
}
