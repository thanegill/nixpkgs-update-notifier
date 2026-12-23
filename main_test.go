package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// With this set, the test binary acts as the program itself, so that tests can check its exit code.
const runMainEnvVar = "TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnvVar) != "" {
		main()

		return
	}
	os.Exit(m.Run())
}

func TestOnce(t *testing.T) {
	pages := map[string]string{
		"/":                   `<a href="foo/">foo/</a>`,
		"/foo":                `<a href="2000-01-01.log">2000-01-01.log</a>`,
		"/foo/2000-01-01.log": "Received ExitFailure 1 when running",
		"/foo/2000-01-02.log": "Received ExitFailure 1 when running",
	}
	serveLogs(t, pages)
	srv := startSMTPServer(t, false)
	dbFile := filepath.Join(t.TempDir(), "data.db")

	run := func(smtpAddr string) (exitCode int) {
		t.Helper()

		cmd := exec.Command(os.Args[0], "-once", "-url", *mainURL, "-db", dbFile, "-apprise.packages", "foo")
		cmd.Env = append(os.Environ(), runMainEnvVar+"=1", fmt.Sprintf("%s=mailtos://user:s3cr@%s?from=bot@example.org&to=me@example.org", appriseURLEnvVar, smtpAddr))
		out, err := cmd.CombinedOutput()
		if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "s3cr") {
			t.Errorf("credentials in output: %s", out)
		}

		return cmd.ProcessState.ExitCode()
	}

	// NOTE: each of these steps depends on the previous ones.
	if code := run(srv.addr); code != 0 || len(srv.received) != 0 {
		t.Errorf("nothing to send: exit code %d, %d messages", code, len(srv.received))
	}

	pages["/foo"] += ` <a href="2000-01-02.log">2000-01-02.log</a>`
	if code := run("127.0.0.1:1"); code != 1 {
		t.Errorf("failed send: expected exit code 1; got: %d", code)
	}

	if code := run(srv.addr); code != 0 || len(srv.received) != 1 {
		t.Errorf("retry: exit code %d, %d messages", code, len(srv.received))
	}
	if code := run(srv.addr); code != 0 || len(srv.received) != 1 {
		t.Errorf("already sent: exit code %d, %d messages", code, len(srv.received))
	}
}

// serveLogs starts a stand-in for the log site, and points mainURL at it.
//
// It maps a path, e.g. "/foo" or "/foo/2000-01-01.log", to a response body.
func serveLogs(t *testing.T, pages map[string]string) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, found := pages[r.URL.Path]
		if !found {
			http.NotFound(w, r)

			return
		}
		fmt.Fprint(w, body)
	}))
	prevURL := *mainURL
	*mainURL = srv.URL

	t.Cleanup(func() {
		*mainURL = prevURL
		srv.Close()
	})
}

func TestFetchLatestLogURL(t *testing.T) {
	serveLogs(t, map[string]string{
		"/foo":   `<a href="../">../</a> <a href="1999-01-01.log">1999-01-01.log</a> <a href="2000-01-01.log">2000-01-01.log</a>`,
		"/empty": `<a href="../">../</a>`,
	})

	t.Run("latest log", func(t *testing.T) {
		url, err := fetchLatestLogURL(ctx, packageURL("foo"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if expected := logURL("foo", "2000-01-01"); url != expected {
			t.Errorf("expected: %s; got: %s", expected, url)
		}
	})

	t.Run("no logs", func(t *testing.T) {
		if _, err := fetchLatestLogURL(ctx, packageURL("empty")); !errors.Is(err, errNoLogs) {
			t.Errorf("expected: %v; got: %v", errNoLogs, err)
		}
	})
}
