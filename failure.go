package main

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	excerptLines      = 10
	excerptLineLength = 200
	versionLength     = 50
)

var (
	// The new version in the diff that the update script made, e.g. `+  version = "1.2.3";`
	diffVersion = regexp.MustCompile(`(?m)^\+\s*version = "([^"\s]+)";`)
	// The new version that nixpkgs-update was started with, e.g. `UPDATE_INFO: foo 1.2.2 -> 1.2.3 https://example.org`
	updateInfo = regexp.MustCompile(`(?m)^Running nixpkgs-update .*UPDATE_INFO: \S+ (\S+) -> (\S+)`)

	ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
)

// failure describes the latest log of a package, when it contains an error.
type failure struct {
	attrPath string
	date     string
	url      string
	// The version that nixpkgs-update tried to update to, or "" if the log doesn't show it.
	version string
	// The last few lines of the log.
	excerpt string
}

func newFailure(attrPath string, log buildLog) failure {
	return failure{
		attrPath: attrPath,
		date:     log.date,
		url:      logURL(attrPath, log.date),
		version:  cleanLine(parseVersion(log.body), versionLength),
		excerpt:  parseExcerpt(log.body),
	}
}

func parseVersion(body []byte) string {
	if m := diffVersion.FindSubmatch(body); m != nil {
		return string(m[1])
	}

	// "0 -> 1" is a placeholder, used when only the update script knows the version.
	if m := updateInfo.FindSubmatch(body); m != nil && !(string(m[1]) == "0" && string(m[2]) == "1") {
		return string(m[2])
	}

	return ""
}

// parseExcerpt returns the end of the log, without blank lines, terminal escapes and structured Nix messages.
func parseExcerpt(body []byte) string {
	text := ansiEscape.ReplaceAllString(strings.ToValidUTF8(string(body), "?"), "")

	var lines []string
	for line := range strings.Lines(text) {
		line = cleanLine(line, excerptLineLength)
		if line == "" || strings.HasPrefix(line, "@nix {") {
			continue
		}
		lines = append(lines, line)
	}

	return strings.Join(lines[max(0, len(lines)-excerptLines):], "\n")
}

// cleanLine makes a line of a log safe to show, and limits its length.
//
// Besides control characters, it removes invisible ones that e.g. change the direction of the text.
func cleanLine(line string, length int) string {
	line = strings.Map(func(r rune) rune {
		if r != '\t' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)) {
			return -1
		}
		return r
	}, line)
	line = strings.TrimRight(line, " \t")

	if runes := []rune(line); len(runes) > length {
		line = string(runes[:length]) + "..."
	}

	return line
}
