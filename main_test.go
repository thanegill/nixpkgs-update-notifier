package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
