package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/andybalholm/brotli"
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

// logSite is a stand-in for the log site.
type logSite struct {
	url string

	mu sync.Mutex
	// Maps a path, e.g. "/foo" or "/foo/2000-01-01.log", to a response body.
	pages map[string]string
	// Maps a path to the status it fails with, or to 0 for a response that is cut off.
	broken map[string]int
	// Like broken, but only for the next request.
	brokenOnce map[string]int
	// Paths that were requested.
	requests []string
}

func (s *logSite) set(path, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pages[path] = body
}

func (s *logSite) breakPage(path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broken[path] = status
}

func (s *logSite) breakPageOnce(path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.brokenOnce[path] = status
}

func (s *logSite) repair(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.broken, path)
}

func (s *logSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.URL.Path)

	status, broken := s.broken[r.URL.Path]
	if once, ok := s.brokenOnce[r.URL.Path]; ok {
		status, broken = once, true
		delete(s.brokenOnce, r.URL.Path)
	}

	if broken && status == 0 {
		w.Header().Set("Content-Length", "1000")
		fmt.Fprint(w, "cut off")
	} else if broken {
		w.WriteHeader(status)
		fmt.Fprint(w, listing())
	} else if body, found := s.pages[r.URL.Path]; found {
		fmt.Fprint(w, body)
	} else {
		http.NotFound(w, r)
	}
}

// serveLogs starts a stand-in for the log site, and points mainURL at it.
func serveLogs(t *testing.T, pages map[string]string) *logSite {
	t.Helper()

	s := &logSite{pages: pages, broken: map[string]int{}, brokenOnce: map[string]int{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	setFlag(t, mainURL, srv.URL)

	return s
}

// listing returns a directory index with the given links.
func listing(hrefs ...string) string {
	var b strings.Builder
	for _, href := range append([]string{"../"}, hrefs...) {
		fmt.Fprintf(&b, "<a href=\"%s\">%s</a>  01-Jan-2000 00:00  -\n", href, href)
	}

	return b.String()
}

const failingLog = "Received ExitFailure 1 when running\n"

// instance is an installation of the program, with its own DB, that is run with -once.
type instance struct {
	t        *testing.T
	site     *logSite
	mail     *smtpServer
	db       string
	packages string
}

// newInstance starts with successful logs for the packages foo and bar, and follows both.
func newInstance(t *testing.T) *instance {
	t.Helper()

	return &instance{
		t: t,
		site: serveLogs(t, map[string]string{
			"/":                   listing("foo/", "bar/"),
			"/foo":                listing("2000-01-01.log"),
			"/foo/2000-01-01.log": "all good\n",
			"/bar":                listing("2000-01-01.log"),
			"/bar/2000-01-01.log": "all good\n",
		}),
		mail:     startSMTPServer(t, false),
		db:       filepath.Join(t.TempDir(), "data.db"),
		packages: "foo,bar",
	}
}

func (i *instance) run(args ...string) (exitCode int, output string) {
	i.t.Helper()

	cmd := exec.Command(os.Args[0], append([]string{"-once", "-retry-pause", "1ms", "-url", i.site.url, "-db", i.db, "-apprise.packages", i.packages}, args...)...)
	cmd.Env = append(os.Environ(), runMainEnvVar+"=1", fmt.Sprintf("%s=mailtos://user:s3cr@%s?from=bot@example.org&to=me@example.org", appriseURLEnvVar, i.mail.addr))
	out, err := cmd.CombinedOutput()
	if _, failed := errors.AsType[*exec.ExitError](err); err != nil && !failed {
		i.t.Fatal(err)
	}
	if strings.Contains(string(out), "s3cr") {
		i.t.Errorf("credentials in output: %s", out)
	}

	return cmd.ProcessState.ExitCode(), string(out)
}

// expect runs the program, and checks its exit code and the subjects of the messages it sends.
func (i *instance) expect(exitCode int, subjects ...string) (output string) {
	i.t.Helper()

	code, output := i.run()
	if code != exitCode {
		i.t.Errorf("expected exit code %d; got: %d\n%s", exitCode, code, output)
	}
	var got []string
	for len(i.mail.received) > 0 {
		got = append(got, (<-i.mail.received).subject)
	}
	if !slices.Equal(got, subjects) {
		i.t.Errorf("expected messages: %q; got: %q\n%s", subjects, got, output)
	}

	return output
}

// fail adds a failing log to a package.
func (i *instance) fail(ap string) {
	i.site.set("/"+ap, listing("2000-01-01.log", "2000-01-02.log"))
	i.site.set("/"+ap+"/2000-01-02.log", failingLog)
}

func TestOnce(t *testing.T) {
	i := newInstance(t)
	i.expect(0)
	i.fail("foo")

	addr := i.mail.addr
	i.mail.addr = "127.0.0.1:1"
	i.expect(1)
	i.mail.addr = addr

	i.expect(0, "nixpkgs-update failed for foo")
	i.expect(0)
}

// A run that could not check everything fails, but still does the rest.
func TestOnceCannotCheck(t *testing.T) {
	const maintenance = "<h1>Maintenance</h1>"

	tt := []struct {
		name     string
		sabotage func(*instance)
		// Whether bar can still be checked.
		barChecked bool
		expected   string
	}{
		{"package page: 500", func(i *instance) { i.site.breakPage("/foo", 500) }, true, "checking foo: HTTP error: 500"},
		{"package page: 429", func(i *instance) { i.site.breakPage("/foo", 429) }, true, "checking foo: HTTP error: 429"},
		{"package page: 404", func(i *instance) { i.site.breakPage("/foo", 404) }, true, "checking foo: HTTP error: 404"},
		{"package page: cut off", func(i *instance) { i.site.breakPage("/foo", 0) }, true, "unexpected EOF"},
		{"package page: not an index", func(i *instance) { i.site.set("/foo", maintenance) }, true, "not a directory index"},
		{"log: 500", func(i *instance) { i.site.breakPage("/foo/2000-01-01.log", 500) }, true, "checking foo: HTTP error: 500"},
		{"log: 404", func(i *instance) { i.site.breakPage("/foo/2000-01-01.log", 404) }, true, "checking foo: HTTP error: 404"},
		{"log: cut off", func(i *instance) { i.site.breakPage("/foo/2000-01-01.log", 0) }, true, "unexpected EOF"},
		{"main page: 500", func(i *instance) { i.site.breakPage("/", 500) }, true, "fetching the list of packages: HTTP error: 500"},
		{"main page: not an index", func(i *instance) { i.site.set("/", maintenance) }, true, "not a directory index"},
		{"main page: empty", func(i *instance) { i.site.set("/", listing()) }, true, "the list is empty"},
		{"unknown package", func(i *instance) { i.packages = "bar,tpyo" }, true, "unknown package: tpyo"},
		{"package removed from the site", func(i *instance) { i.site.set("/", listing("bar/")) }, true, "unknown package: foo"},
		{"everything", func(i *instance) {
			for _, path := range []string{"/", "/foo", "/bar"} {
				i.site.breakPage(path, 503)
			}
		}, false, "checking bar: HTTP error: 503"},
	}

	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			i := newInstance(t)
			i.expect(0)

			v.sabotage(i)
			i.fail("bar")

			var subjects []string
			if v.barChecked {
				subjects = []string{"nixpkgs-update failed for bar"}
			}
			if output := i.expect(1, subjects...); !strings.Contains(output, v.expected) {
				t.Errorf("expected %q in: %s", v.expected, output)
			}
		})
	}
}

// Whatever was wrong, a failure is still sent once the site is back.
func TestOutageDoesNotLoseFailures(t *testing.T) {
	for _, path := range []string{"/", "/foo", "/foo/2000-01-02.log"} {
		for _, status := range []int{0, 404, 429, 500} {
			t.Run(fmt.Sprintf("%s: %d", path, status), func(t *testing.T) {
				i := newInstance(t)
				i.packages = "foo"
				i.expect(0)

				i.fail("foo")
				i.site.breakPage(path, status)
				if path == "/" {
					// The packages from the last run are still checked.
					i.expect(1, "nixpkgs-update failed for foo")
				} else {
					i.expect(1)
					i.site.repair(path)
					i.expect(0, "nixpkgs-update failed for foo")
				}
				i.site.repair(path)
				i.expect(0)
			})
		}
	}
}

func TestShortOutage(t *testing.T) {
	for _, status := range []int{429, 500, 503} {
		i := newInstance(t)
		i.expect(0)
		i.fail("foo")
		for _, path := range []string{"/", "/foo", "/foo/2000-01-02.log", "/bar"} {
			i.site.breakPageOnce(path, status)
		}
		i.expect(0, "nixpkgs-update failed for foo")
	}
}

func TestRetriesAreLimited(t *testing.T) {
	setFlag(t, retryPause, time.Millisecond)
	site := serveLogs(t, map[string]string{})

	for status, expected := range map[int]int{404: 1, 403: 1, 429: 2, 500: 2} {
		site.breakPage("/foo", status)
		site.requests = nil
		if _, err := makeRequest(ctx, packageURL("foo")); err == nil {
			t.Errorf("%d: expected an error", status)
		}
		if got := len(site.requests); got != expected {
			t.Errorf("%d: expected %d requests; got: %d", status, expected, got)
		}
	}
}

func TestMainPageTimesOut(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })
	addPackages("foo")
	setFlag(t, apprisePackages, "foo")
	if err := syncAppriseSubs(ctx); err != nil {
		t.Fatal(err)
	}
	queueFailure(ctx, failure{attrPath: "foo", date: "2000-01-02"})
	h = handlers{logFetcher: fetchLatestLog, dateFetcher: fetchLatestLogDate}

	stall := make(chan struct{})
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()
		<-stall
	}))
	defer srv.Close()
	defer close(stall)
	setFlag(t, mainURL, srv.URL)
	setFlag(t, retryPause, time.Millisecond)
	setFlag(t, &httpClient.Timeout, 100*time.Millisecond)

	var sent []string
	err := checkErrors(ctx, appriseNotifier{send: func(title, body string) error {
		sent = append(sent, title)
		return nil
	}})

	if !isTimeout(err) {
		t.Errorf("expected a timeout; got: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if expected := []string{"/", "/"}; !slices.Equal(requests, expected) {
		t.Errorf("expected requests: %q; got: %q", expected, requests)
	}
	if expected := []string{"nixpkgs-update failed for foo"}; !slices.Equal(sent, expected) {
		t.Errorf("expected messages: %q; got: %q", expected, sent)
	}
}

func TestQueueIsSentDuringOutage(t *testing.T) {
	i := newInstance(t)
	i.expect(0)
	i.fail("foo")
	i.mail.setAuthError("refused")
	i.expect(1)

	i.mail.setAuthError("")
	for _, path := range []string{"/", "/foo", "/bar"} {
		i.site.breakPage(path, 500)
	}
	i.expect(1, "nixpkgs-update failed for foo")
}

// A package can be missing from the log site for one run, while its failure is still queued.
func TestQueueOfMissingPackageIsSent(t *testing.T) {
	stubMaintainerIndex()

	for _, v := range []struct{ follow, packages string }{{"asymmetric", ""}, {"", "btrbk,diceware"}} {
		t.Run(v.follow+v.packages, func(t *testing.T) {
			if err := setupDB(ctx, ":memory:"); err != nil {
				panic(err)
			}
			h = handlers{logFetcher: fetchLatestLog, dateFetcher: fetchLatestLogDate}
			site := serveLogs(t, map[string]string{
				"/":                        listing("btrbk/", "diceware/"),
				"/btrbk":                   listing("2000-01-01.log"),
				"/btrbk/2000-01-01.log":    "all good\n",
				"/diceware":                listing("2000-01-01.log"),
				"/diceware/2000-01-01.log": "all good\n",
			})
			setFlag(t, appriseFollow, v.follow)
			setFlag(t, apprisePackages, v.packages)

			sendErr := errors.New("server is down")
			var sent []string
			n := appriseNotifier{send: func(title, body string) error {
				if sendErr == nil {
					sent = append(sent, title)
				}
				return sendErr
			}}

			checkErrors(ctx, n)
			site.set("/btrbk", listing("2000-01-02.log"))
			site.set("/btrbk/2000-01-02.log", failingLog)
			checkErrors(ctx, n)
			site.set("/", listing("diceware/"))
			checkErrors(ctx, n)
			site.set("/", listing("btrbk/", "diceware/"))
			sendErr = nil
			checkErrors(ctx, n)
			checkErrors(ctx, n)

			if expected := []string{"nixpkgs-update failed for btrbk"}; !slices.Equal(sent, expected) {
				t.Errorf("expected: %q; got: %q", expected, sent)
			}
		})
	}
}

func TestRemovedPackageReturns(t *testing.T) {
	i := newInstance(t)
	i.packages = "foo"
	i.expect(0)

	i.site.set("/", listing("bar/"))
	i.expect(1)

	i.fail("foo")
	i.site.set("/", listing("foo/", "bar/"))
	i.expect(0, "nixpkgs-update failed for foo")
}

func TestPackageAddedToConfiguration(t *testing.T) {
	i := newInstance(t)
	i.packages = "foo"
	i.expect(0)

	// New to the site as well, so the list has to be fetched in each run
	i.site.set("/", listing("foo/", "bar/", "baz/"))
	i.site.set("/baz", listing("2000-01-01.log"))
	i.site.set("/baz/2000-01-01.log", failingLog)
	i.packages = "foo,baz"
	i.expect(0)

	i.fail("baz")
	i.expect(0, "nixpkgs-update failed for baz")
}

func TestFirstLogOfPackage(t *testing.T) {
	i := newInstance(t)
	i.site.set("/foo", listing())
	i.expect(0)
	i.expect(0)

	i.fail("foo")
	i.expect(0, "nixpkgs-update failed for foo")
}

func TestLogThatIsStillWritten(t *testing.T) {
	today := time.Now().UTC().Format(time.DateOnly)
	page := listing("2000-01-01.log", today+".log")
	log := "/foo/" + today + ".log"

	t.Run("new log", func(t *testing.T) {
		i := newInstance(t)
		i.expect(0)

		i.site.set("/foo", page)
		i.site.set(log, "Running nixpkgs-update\n")
		i.expect(0)
		i.site.set(log, "Running nixpkgs-update\n"+failingLog)
		i.expect(0, "nixpkgs-update failed for foo")
		i.expect(0)
	})

	t.Run("at the time of the subscription", func(t *testing.T) {
		i := newInstance(t)
		i.site.set("/foo", page)
		i.site.set(log, "Running nixpkgs-update\n")
		i.expect(0)

		i.site.set(log, "Running nixpkgs-update\n"+failingLog)
		i.expect(0, "nixpkgs-update failed for foo")
		i.expect(0)
	})

	t.Run("failed before the subscription", func(t *testing.T) {
		i := newInstance(t)
		i.site.set("/foo", page)
		i.site.set(log, failingLog)
		i.expect(0)
		i.expect(0)
	})
}

func TestMayGrow(t *testing.T) {
	for days, expected := range map[int]bool{0: true, 1: true, 2: false, 10: false} {
		if got := mayGrow(time.Now().UTC().AddDate(0, 0, -days).Format(time.DateOnly)); got != expected {
			t.Errorf("%d days ago: expected: %v; got: %v", days, expected, got)
		}
	}
}

func TestDryRunReportsFetchErrors(t *testing.T) {
	i := newInstance(t)
	if code, output := i.run("-apprise.dry-run"); code != 0 || !strings.Contains(output, "No failures") {
		t.Errorf("exit code %d: %s", code, output)
	}

	i.site.breakPage("/foo", 500)
	if code, output := i.run("-apprise.dry-run"); code != 1 || strings.Contains(output, "No failures") || !strings.Contains(output, "HTTP error: 500") {
		t.Errorf("exit code %d: %s", code, output)
	}
}

func TestDryRunPrintsAllFailures(t *testing.T) {
	i := newInstance(t)
	pages := []string{}
	names := []string{}
	for n := range maxFailuresPerMessage + 2 {
		name := fmt.Sprintf("foo%03d", n)
		names = append(names, name)
		pages = append(pages, name+"/")
		i.site.set("/"+name, listing("2000-01-01.log"))
		i.site.set("/"+name+"/2000-01-01.log", failingLog)
	}
	i.site.set("/", listing(pages...))
	i.packages = strings.Join(names, ",")

	code, output := i.run("-apprise.dry-run")
	if n := strings.Count(output, "Package: "); code != 0 || n != len(names) {
		t.Errorf("exit code %d, %d failures: %s", code, n, output)
	}
	if !strings.Contains(output, "and 2 more, in the next message\n\nSubject: nixpkgs-update: 2 failures\n") {
		t.Errorf("no second message: %s", output)
	}
}

func TestUnknownMaintainer(t *testing.T) {
	stubMaintainerIndex()
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	addPackages("btrbk")
	setFlag(t, appriseFollow, "nonexistent")

	if err := syncAppriseSubs(ctx); err == nil || !strings.Contains(err.Error(), "no packages found for maintainer nonexistent") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestStoreAttrPathsKeepsDates(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	site := serveLogs(t, map[string]string{"/": listing("foo/", "bar/", "~workers/")})
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })

	state := func() (state string) {
		t.Helper()
		if err := storeAttrPaths(ctx, site.url+"/"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := db.QueryRow("SELECT group_concat(attr_path || ' ' || ifnull(last_visited, 'NULL') || ' ' || listed, ', ' ORDER BY attr_path) FROM packages").Scan(&state); err != nil {
			panic(err)
		}
		return state
	}

	if got, expected := state(), "bar NULL 1, foo NULL 1"; got != expected {
		t.Errorf("expected: %s; got: %s", expected, got)
	}
	if err := subscribe(ctx, "foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, expected := state(), "bar NULL 1, foo 2000-01-01 1"; got != expected {
		t.Errorf("expected: %s; got: %s", expected, got)
	}
	site.set("/", listing("bar/"))
	if got, expected := state(), "bar NULL 1, foo 2000-01-01 0"; got != expected {
		t.Errorf("expected: %s; got: %s", expected, got)
	}
}

func TestStalledServer(t *testing.T) {
	stall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/body" {
			w.(http.Flusher).Flush()
		}
		<-stall
	}))
	defer srv.Close()
	defer close(stall)

	if httpClient.Timeout == 0 || packagesClient.Timeout == 0 {
		t.Error("requests have no timeout")
	}
	setFlag(t, retryPause, time.Millisecond)
	setFlag(t, &httpClient.Timeout, 50*time.Millisecond)

	for _, path := range []string{"/header", "/body"} {
		if _, err := makeRequest(ctx, srv.URL+path); err == nil {
			t.Errorf("%s: expected an error", path)
		}
	}
}

func TestReadEnds(t *testing.T) {
	for in, expected := range map[string]string{
		"":              "",
		"abc":           "abc",
		"abcdef":        "abcdef",
		"abcdefg":       "abcefg",
		"abc-------xyz": "abcxyz",
	} {
		// Read byte by byte, too, since that is up to the network
		for _, r := range []io.Reader{strings.NewReader(in), iotest.OneByteReader(strings.NewReader(in))} {
			got, err := readEnds(r, 3)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got) != expected {
				t.Errorf("%q: expected: %q; got: %q", in, expected, got)
			}
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestReadEndsDoesNotKeepTheMiddle(t *testing.T) {
	const n = 1 << 20
	var used runtime.MemStats
	left := 100 * n
	r := readerFunc(func(p []byte) (int, error) {
		if left == 0 {
			runtime.GC()
			runtime.ReadMemStats(&used)
			return 0, io.EOF
		}
		read := min(len(p), left)
		left -= read
		return read, nil
	})

	if _, err := readEnds(r, n); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if used.HeapAlloc > 30*n {
		t.Errorf("%d MB in use", used.HeapAlloc/n)
	}
}

func TestFetchLatestLogURL(t *testing.T) {
	serveLogs(t, map[string]string{
		"/foo":   listing("1999-01-01.log", "2000-01-01.log", "1999-12-31.log", "zzz.log", "9999-01-01.log.gz"),
		"/empty": listing(),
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

func TestOnceFollow(t *testing.T) {
	i := newInstance(t)
	i.packages = ""
	var packages bytes.Buffer
	w := brotli.NewWriter(&packages)
	fmt.Fprint(w, `{"packages": {"foo": {"meta": {"maintainers": [{"github": "someone"}]}}, "bar": {"meta": {"maintainers": []}}}}`)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	i.site.set("/packages.json.br", packages.String())
	args := []string{"-apprise.follow", "someone", "-packages-url", i.site.url + "/packages.json.br"}

	run := func(expectedCode, expectedMessages int) string {
		t.Helper()
		code, output := i.run(args...)
		if code != expectedCode || len(i.mail.received) != expectedMessages {
			t.Errorf("exit code %d, %d messages: %s", code, len(i.mail.received), output)
		}
		for len(i.mail.received) > 0 {
			<-i.mail.received
		}
		return output
	}

	run(0, 0)
	i.fail("bar")
	run(0, 0)

	// Packages found by an earlier run are still checked
	i.fail("foo")
	i.site.breakPage("/packages.json.br", 503)
	if output := run(1, 1); !strings.Contains(output, "fetching packages.json: HTTP error: 503") {
		t.Errorf("unexpected output: %s", output)
	}

	i.site.repair("/packages.json.br")
	i.site.breakPageOnce("/packages.json.br", 503)
	run(0, 0)

	args[1] = "nobody"
	if output := run(1, 0); !strings.Contains(output, "no packages found for maintainer nobody") {
		t.Errorf("unexpected output: %s", output)
	}
}

func TestStrayArguments(t *testing.T) {
	i := newInstance(t)
	if code, output := i.run("bar", "-debug"); code != restartExitCode || !strings.Contains(output, "unexpected arguments") {
		t.Errorf("exit code %d: %s", code, output)
	}
}

func TestUserAgent(t *testing.T) {
	req, err := newReqWithUA(ctx, "https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("User-Agent"); !strings.Contains(got, "/thanegill/") {
		t.Errorf("not this fork: %s", got)
	}
}
