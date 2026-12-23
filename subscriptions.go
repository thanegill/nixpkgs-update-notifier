package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

func isListed(ctx context.Context, ap string) (exists bool, err error) {
	err = db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM packages WHERE listed AND attr_path = ?)", ap).Scan(&exists)

	return exists, err
}

func isSubscribed(ctx context.Context, ap string) (exists bool, err error) {
	err = db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM subscriptions WHERE attr_path = ?)", ap).Scan(&exists)

	return exists, err
}

// 1. looks up the handle (lowercased) in the maintainer index
// 2. uses SQL to intersect the resulting attr paths with the list of tracked packages
func findPackagesForHandle(ctx context.Context, handle string) ([]string, error) {
	mps := mIndex.packages(handle)

	// Create the right number of placeholders: "(?,?,?)"
	qmarks := make([]string, len(mps))
	args := make([]any, len(mps))
	for i, v := range mps {
		qmarks[i] = "?"
		args[i] = v
	}
	placeholders := strings.Join(qmarks, ",")

	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT attr_path FROM packages WHERE listed AND attr_path IN (%s) ORDER BY attr_path", placeholders), args...)
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	aps := make([]string, 0)
	for rows.Next() {
		var ap string
		if err = rows.Scan(&ap); err != nil {
			panic(err)
		}
		aps = append(aps, ap)
	}
	if err = rows.Err(); err != nil {
		panic(err)
	}

	return aps, nil
}

// subscribe fetches a last_visited date, adds it to the packages table, and adds an entry into the subscriptions table.
//
// Before adding a subscription, add the date of the last available log for the
// package, so that if the program stops for any reason, we don't notify the
// user of a stale error log.
//
// i.e. we want to avoid e.g.:
// - we add a subscription for package foo at time t
// - package foo has a failure that predates the subscription, t - 1
// - program stops before the next tick
// - therefore, foo.last_visited is nil
// - when program starts again, we'll iterate over subs and find foo
// - we will fetch the latest log and because it's a failure, notify
// - but the log predates the subscription, so we notified on a stale log
//
// NOTE: this invariant is also enforced via an SQL trigger.
//
// If the package was subscribed to before, the date is kept, so that a failure
// in between is not lost. If it has no logs yet, the first one will be new.
func subscribe(ctx context.Context, ap string) error {
	slog.Debug("subscribing", "attr_path", ap)

	var visited bool
	if err := db.QueryRowContext(ctx, "SELECT last_visited IS NOT NULL FROM packages WHERE attr_path = ?", ap).Scan(&visited); err != nil {
		return err
	}

	if !visited {
		date, err := h.dateFetcher(ctx, packageURL(ap))
		if err != nil && !errors.Is(err, errNoLogs) {
			return err
		}
		if _, err := db.ExecContext(ctx, "UPDATE packages SET last_visited = ? WHERE attr_path = ?", date, ap); err != nil {
			return err
		}
	}

	if _, err := db.ExecContext(ctx, "INSERT INTO subscriptions(attr_path) VALUES (?)", ap); err != nil {
		return err
	}

	return nil
}
