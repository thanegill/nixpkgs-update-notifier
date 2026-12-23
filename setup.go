package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
)

func setupDB(ctx context.Context, path string) (err error) {
	db, err = sql.Open("sqlite3", fmt.Sprintf("%s?_journal_mode=WAL&_synchronous=NORMAL&_foreign_keys=true", path))
	if err != nil {
		return
	}

	if err = db.PingContext(ctx); err != nil {
		return
	}

	if _, err = db.ExecContext(ctx, ddl); err != nil {
		return
	}

	return
}

func setupLogger() {
	opts := &slog.HandlerOptions{}

	if *debug {
		opts.Level = slog.LevelDebug
	}

	h := slog.NewTextHandler(os.Stderr, opts)
	slog.SetDefault(slog.New(h))
}
