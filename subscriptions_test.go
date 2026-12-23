package main

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"testing"
)

var ctx = context.Background()

func init() {
	slog.SetLogLoggerLevel(slog.LevelError)
}

func TestFindPackagesForHandle(t *testing.T) {
	stubMaintainerIndex()

	t.Run("existing handle", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		expected := []string{
			"asc-key-to-qr-code-gif",
			"btrbk",
			"btrfs-list",
			"diceware",
			"evmdis",
			"ledger-udev-rules",
			"python3Packages.diceware",
			"siji",
			"ssb-patchwork",
		}
		all := append([]string{"foo", "bar"}, expected...)

		addPackages(all...)

		t.Run("case match", func(t *testing.T) {
			got, err := findPackagesForHandle(ctx, "asymmetric")
			if err != nil {
				panic(err)
			}

			if !slices.Equal(expected, got) {
				t.Errorf("expected: %v\ngot: %v", expected, got)
			}
		})
		t.Run("case mismatch", func(t *testing.T) {
			got, err := findPackagesForHandle(ctx, "ASYMMETRIC")
			if err != nil {
				panic(err)
			}

			if !slices.Equal(expected, got) {
				t.Errorf("expected: %v\ngot: %v", expected, got)
			}
		})
	})

	t.Run("non-existing handle", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		got, err := findPackagesForHandle(ctx, "foobar")
		if err != nil {
			panic(err)
		}

		expected := []string{}

		if !slices.Equal(expected, got) {
			t.Errorf("expected: %v\ngot: %v", expected, got)
		}
	})

	t.Run("substring package match", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		expected := []string{
			"asc-key-to-qr-code-gif",
			"btrbk",
			"btrfs-list",
			"diceware",
			"evmdis",
			"ledger-udev-rules",
			"python3Packages.diceware",
			"siji",
			"ssb-patchwork",
		}
		all := append([]string{"valgrind", "valgrind-light"}, expected...)
		addPackages(all...)

		got, err := findPackagesForHandle(ctx, "asymmetric")
		if err != nil {
			panic(err)
		}

		// the former has maiintaner asymmetric-foo, the latter foo-asymmetric
		for _, s := range []string{"valgrind", "valgrind-light"} {
			if slices.Contains(got, s) {
				t.Errorf("should not have subscribed to %s", s)
			}
		}
	})

	t.Run("empty maintainers list", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		// nix-generate-from-cpan has an empty meta.maintainers list
		addPackages("nix-generate-from-cpan", "nix-serve")

		got, err := findPackagesForHandle(ctx, "edolstra")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := []string{"nix-serve"}
		if !slices.Equal(expected, got) {
			t.Errorf("expected: %v\ngot: %v", expected, got)
		}
	})

	t.Run("maintainer without github field", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		// nixpkgs-lint has a maintainer entry missing the "github" field
		addPackages("nixpkgs-lint", "nix-serve")

		got, err := findPackagesForHandle(ctx, "edolstra")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := []string{"nix-serve"}
		if !slices.Equal(expected, got) {
			t.Errorf("expected: %v\ngot: %v", expected, got)
		}
	})

	t.Run("missing maintainers key", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		// nixStatic has no meta.maintainers key
		addPackages("nixStatic", "nix-serve")

		got, err := findPackagesForHandle(ctx, "edolstra")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := []string{"nix-serve"}
		if !slices.Equal(expected, got) {
			t.Errorf("expected: %v\ngot: %v", expected, got)
		}
	})

	t.Run("empty handle", func(t *testing.T) {
		if err := setupDB(ctx, ":memory:"); err != nil {
			panic(err)
		}

		// nixpkgs-lint has a maintainer without github, which must not match an empty handle
		addPackages("nixpkgs-lint", "nix-serve")

		got, err := findPackagesForHandle(ctx, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(got) != 0 {
			t.Errorf("expected no packages, got: %v", got)
		}
	})
}

func TestSubscribeSetsMissingDate(t *testing.T) {
	if err := setupDB(ctx, ":memory:"); err != nil {
		panic(err)
	}
	today := "2000-01-01"
	stubLogs(func(string) buildLog { return buildLog{date: today} })

	addPackages("foo")
	if _, err := db.Exec("INSERT INTO packages(attr_path, last_visited) VALUES (?, ?)", "bar", "1970-01-01"); err != nil {
		panic(err)
	}

	for ap, expected := range map[string]string{"foo": today, "bar": "1970-01-01"} {
		if err := subscribe(ctx, ap); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var lv string
		if err := db.QueryRow("SELECT last_visited FROM packages WHERE attr_path = ?", ap).Scan(&lv); err != nil {
			panic(err)
		}
		if lv != expected {
			t.Errorf("%s: expected: %s; got: %s", ap, expected, lv)
		}
	}
}

// TODO add a last_visited argument? what to do when it's irrelevant?
func addPackages(aps ...string) {
	for _, ap := range aps {
		if _, err := db.Exec("INSERT INTO packages(attr_path) VALUES (?)", ap); err != nil {
			panic(err)
		}
	}
}

func stubMaintainerIndex() {
	f, err := os.Open("testdata/packages.json")
	if err != nil {
		panic(err)
	}
	defer f.Close()

	idx, err := buildMaintainerIndex(f)
	if err != nil {
		panic(err)
	}

	mIndex = idx
}
