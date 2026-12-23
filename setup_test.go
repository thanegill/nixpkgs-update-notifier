package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupDBRefusesOtherSchema(t *testing.T) {
	// The start of the schema of the Matrix bot, which has no version
	const oldDDL = `
CREATE TABLE subscriptions (id INTEGER PRIMARY KEY, roomid TEXT NOT NULL, mxid TEXT NOT NULL, attr_path TEXT NOT NULL) STRICT;
CREATE TABLE packages (attr_path TEXT PRIMARY KEY, last_visited TEXT) STRICT;`

	for name, ddl := range map[string]string{
		"old":   oldDDL,
		"newer": "CREATE TABLE packages (attr_path TEXT PRIMARY KEY) STRICT; PRAGMA user_version = 1000;",
	} {
		t.Run(name, func(t *testing.T) {
			i := newInstance(t)
			old, err := sql.Open("sqlite3", i.db)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := old.Exec(ddl); err != nil {
				t.Fatal(err)
			}
			old.Close()

			if output := i.expect(restartExitCode); !strings.Contains(output, "made by another version") {
				t.Errorf("unexpected output: %s", output)
			}
		})
	}
}

func TestSetupDBTwice(t *testing.T) {
	path := "file:" + filepath.Join(t.TempDir(), "data.db")
	for range 2 {
		if err := setupDB(ctx, path); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		db.Close()
	}
}

func TestSubscribedPackageCannotBeDeleted(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	stubLogs(func(string) buildLog { return buildLog{date: "2000-01-01"} })
	addPackages("foo")
	if err := subscribe(ctx, "foo"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := db.Exec("DELETE FROM packages WHERE attr_path = 'foo'"); err == nil {
		t.Error("expected an error")
	}
}
