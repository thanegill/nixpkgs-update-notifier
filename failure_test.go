package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asymmetric/nixpkgs-update-notifier/regexes"
)

func mustReadLog(t *testing.T, name string) []byte {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("testdata/logs", name))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	return body
}

// The fixtures are unmodified logs from the log site.
func TestNewFailure_Fixtures(t *testing.T) {
	tt := []struct {
		log     string
		version string
		// first and last line of the excerpt
		first string
		last  string
	}{
		{
			log:     "build-failure.txt",
			version: "7.57.01",
			first:   "  - chardet==7.7.0 not satisfied by version 5.2.0",
			last:    "  - passlib==1.9.6 not satisfied by version 1.9.4",
		},
		{
			// UPDATE_INFO says "0 -> 1", the diff has the version
			log:     "placeholder-version.txt",
			version: "2.0.1",
			first:   "Sourcing python-namespaces-hook",
			last:    `substituteStream() in derivation python3.14-pyppeteer-ng-2.0.1: ERROR: pattern typing_inspect\ =\ \{\ version\ =\"\^0.5.0\" doesn't match anything in file 'pyproject.toml'`,
		},
		{
			// UPDATE_INFO says "0 -> 1", and there is no diff
			log:     "update-script-failure.txt",
			version: "",
			last:    "The update script for python3.14-panzi-json-logic-1.0.1 failed with exit code 1",
		},
	}

	for _, v := range tt {
		t.Run(v.log, func(t *testing.T) {
			body := mustReadLog(t, v.log)
			if !regexes.Error().Match(body) {
				t.Error("not detected as a failure")
			}

			f := newFailure("foo", buildLog{date: "2000-01-01", body: body})

			if f.version != v.version {
				t.Errorf("version: expected: %q; got: %q", v.version, f.version)
			}

			lines := strings.Split(f.excerpt, "\n")
			if len(lines) != excerptLines {
				t.Errorf("expected %d lines, got: %d", excerptLines, len(lines))
			}
			if first := lines[0]; v.first != "" && first != v.first {
				t.Errorf("first line: expected: %q; got: %q", v.first, first)
			}
			if last := lines[len(lines)-1]; last != v.last {
				t.Errorf("last line: expected: %q; got: %q", v.last, last)
			}
		})
	}
}

func TestParseVersion(t *testing.T) {
	tt := []struct {
		name     string
		body     string
		expected string
	}{
		{
			name:     "no diff",
			body:     "Running nixpkgs-update (https://example.org) with UPDATE_INFO: foo 1.0 -> 1.1 https://example.org/foo\n",
			expected: "1.1",
		},
		{
			name:     "unrelated text",
			body:     "-  version = \"1.0\";\nfoo 1.0 -> 1.1\n",
			expected: "",
		},
	}

	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			if got := parseVersion([]byte(v.body)); got != v.expected {
				t.Errorf("expected: %q; got: %q", v.expected, got)
			}
		})
	}
}

func TestParseExcerpt(t *testing.T) {
	tt := []struct {
		name     string
		body     string
		expected string
	}{
		{
			name:     "noise",
			body:     "\x1b[1mbold\x1b[0m\r\n\n@nix { \"action\": \"setPhase\" }\n\x07  indented  \n",
			expected: "bold\n  indented",
		},
		{
			name:     "long line",
			body:     strings.Repeat("é", excerptLineLength+1),
			expected: strings.Repeat("é", excerptLineLength) + "...",
		},
		{
			name:     "invisible characters",
			body:     "abc \u202egnp.exe\u200b\u2028x\ty\u0085\n",
			expected: "abc gnp.exex\ty",
		},
		{
			name:     "invalid utf-8",
			body:     "a\xffb",
			expected: "a?b",
		},
		{
			name:     "empty log",
			body:     "",
			expected: "",
		},
	}

	for _, v := range tt {
		t.Run(v.name, func(t *testing.T) {
			if got := parseExcerpt([]byte(v.body)); got != v.expected {
				t.Errorf("expected: %q; got: %q", v.expected, got)
			}
		})
	}
}

func TestNewFailure_HostileVersion(t *testing.T) {
	for version, expected := range map[string]string{
		"1\x1b]0;x\x07\u202e2":    "1]0;x2",
		strings.Repeat("9", 1000): strings.Repeat("9", versionLength) + "...",
	} {
		f := newFailure("foo", buildLog{body: []byte("+  version = \"" + version + "\";\n")})
		if f.version != expected {
			t.Errorf("expected: %q; got: %q", expected, f.version)
		}
	}
}
