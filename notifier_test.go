package main

import (
	"context"
	"slices"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

func TestMatrixNotifier(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}

	latest := buildLog{date: "2000-01-01", failed: true}
	var sent []string
	h = handlers{
		logFetcher: func(ctx context.Context, url string) (buildLog, error) {
			return latest, nil
		},
		dateFetcher: func(ctx context.Context, url string) (string, error) {
			return latest.date, nil
		},
		sender: func(ctx context.Context, text string, room id.RoomID) (*mautrix.RespSendEvent, error) {
			sent = append(sent, room.String()+": "+text)
			return nil, nil
		},
	}
	useNotifiers(t, matrixNotifier{})

	addPackages("foo", "bar")
	sub("foo")

	steps := []struct {
		name     string
		latest   buildLog
		expected []string
	}{
		{
			name:   "failure that predates the subscription",
			latest: latest,
		},
		{
			name:     "new failure",
			latest:   buildLog{date: "2000-01-02", failed: true},
			expected: []string{"test-room: New build error for package `foo`: https://nixpkgs-update-logs.nix-community.org/foo/2000-01-02.log"},
		},
		{
			name:   "same failure again",
			latest: buildLog{date: "2000-01-02", failed: true},
		},
		{
			name:   "new success",
			latest: buildLog{date: "2000-01-03"},
		},
	}

	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			sent = nil
			latest = s.latest

			updateSubs(ctx)

			if !slices.Equal(sent, s.expected) {
				t.Errorf("expected: %q\ngot: %q", s.expected, sent)
			}
		})
	}
}

// useNotifiers sets the notifiers for the duration of a test.
func useNotifiers(t *testing.T, ns ...notifier) {
	t.Helper()

	prev := notifiers
	notifiers = ns
	t.Cleanup(func() { notifiers = prev })
}
