package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
)

const restartExitCode = 100

type HTTPError struct {
	StatusCode int
}

// Caches ETAG send by channels.nixos.org.
var packagesETag string

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP error: %d", e.StatusCode)
}

func newReqWithUA(ctx context.Context, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "https://github.com/thanegill/nixpkgs-update-notifier")

	return req, nil
}

// The list of packages has a few megabytes.
const maxPageSize = 64 << 20

func makeRequest(ctx context.Context, url string) ([]byte, error) {
	return fetch(ctx, url, func(r io.Reader) ([]byte, error) {
		body, err := io.ReadAll(io.LimitReader(r, maxPageSize+1))
		if err == nil && len(body) > maxPageSize {
			return nil, errors.New("the page is too large")
		}

		return body, err
	})
}

// A log is usually a few kilobytes. Of one larger than twice this, only the start and the end are read.
const maxLogPart = 8 << 20

func fetchLog(ctx context.Context, url string) ([]byte, error) {
	return fetch(ctx, url, func(r io.Reader) ([]byte, error) { return readEnds(r, maxLogPart) })
}

func fetch(ctx context.Context, url string, read func(io.Reader) ([]byte, error)) (body []byte, err error) {
	err = retryOnce(url, func() error {
		body, err = tryFetch(ctx, url, read)
		return err
	})

	return body, err
}

// retryOnce calls get again after a pause if it failed in a way that might be over by then.
func retryOnce(url string, get func() error) error {
	err := get()
	if !isTemporary(err) {
		return err
	}

	slog.Warn("request failed, trying once more", "url", url, "err", err, "pause", *retryPause)
	time.Sleep(*retryPause)

	return get()
}

func isTemporary(err error) bool {
	if e, ok := errors.AsType[*HTTPError](err); ok {
		return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
	}

	return isTimeout(err)
}

func isTimeout(err error) bool {
	e, ok := errors.AsType[net.Error](err)

	return ok && e.Timeout()
}

func tryFetch(ctx context.Context, url string, read func(io.Reader) ([]byte, error)) ([]byte, error) {
	req, err := newReqWithUA(ctx, url)
	if err != nil {
		return nil, err
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{StatusCode: resp.StatusCode}
	}

	body, err := read(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", url, err)
	}

	return body, nil
}

// readEnds returns the first and the last n bytes of r, or all of it if it isn't longer than that.
func readEnds(r io.Reader, n int) ([]byte, error) {
	head, err := io.ReadAll(io.LimitReader(r, int64(n)))
	if err != nil {
		return nil, err
	}

	var tail []byte
	buf := make([]byte, min(n, 1<<20))
	for {
		read, err := r.Read(buf)
		tail = append(tail, buf[:read]...)
		if len(tail) > 2*n {
			tail = slices.Clone(tail[len(tail)-n:])
		}
		if err == io.EOF {
			return append(head, tail[max(0, len(tail)-n):]...), nil
		} else if err != nil {
			return nil, err
		}
	}
}

// Given a log url, returns its date.
//
// date looks like 2024-12-10
func getDate(url string) (date string) {
	components := strings.Split(url, "/")

	date = strings.TrimSuffix(components[len(components)-1], ".log")

	return
}

// Returns the full package URL by appending its attr_path to the base URL.
func packageURL(attrPath string) string {
	return fmt.Sprintf("%s/%s", strings.Trim(*mainURL, "/"), strings.Trim(attrPath, "/"))
}

func logURL(attrPath, date string) string {
	purl := packageURL(attrPath)

	return fmt.Sprintf("%s/%s.log", purl, date)
}

// This one should be used if there's an irrecoverable problem, e.g. IO with the DB.
func fatal(err error) {
	slog.Error("error", "err", err)
	os.Exit(restartExitCode)
}

// TODO: log duration of the whole thing to Info
// Fetches the packages.json.br, unpacks it and parses it.
func fetchPackagesJSON(ctx context.Context) error {
	return retryOnce(*packagesURL, func() error { return tryFetchPackagesJSON(ctx) })
}

func tryFetchPackagesJSON(ctx context.Context) error {
	slog.Debug("downloading packages.json.br")

	start := time.Now()
	req, err := newReqWithUA(ctx, *packagesURL)
	if err != nil {
		return err
	}

	if packagesETag != "" {
		req.Header.Set("If-None-Match", packagesETag)
	}
	resp, err := packagesClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		slog.Debug("packages.json unchanged", "elapsed", time.Since(start))
		return nil
	case http.StatusOK: // just exit switch and continue
	default:
		return &HTTPError{StatusCode: resp.StatusCode}
	}

	slog.Debug("parsing packages.json")
	idx, err := buildMaintainerIndex(brotli.NewReader(resp.Body))
	if err != nil {
		return err
	}

	mIndex = idx

	slog.Info("package.json handling completed", "elapsed", time.Since(start), "handles", len(idx))

	return nil
}
