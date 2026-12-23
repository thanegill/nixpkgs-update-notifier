package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
)

// Has to be changed whenever schema.sql is. There are no migrations.
const schemaVersion = 1

func setupDB(ctx context.Context, path string) (err error) {
	db, err = sql.Open("sqlite3", fmt.Sprintf("%s?_journal_mode=WAL&_synchronous=NORMAL&_foreign_keys=true", path))
	if err != nil {
		return
	}

	if err = db.PingContext(ctx); err != nil {
		return
	}

	var version, tables int
	if err = db.QueryRowContext(ctx, "SELECT user_version, (SELECT COUNT(*) FROM sqlite_master WHERE type = 'table') FROM pragma_user_version").Scan(&version, &tables); err != nil {
		return
	}
	if tables > 0 && version != schemaVersion {
		return fmt.Errorf("the database %s was made by another version of this program (schema %d, expected %d): move it away to start with a new one", path, version, schemaVersion)
	}

	if _, err = db.ExecContext(ctx, fmt.Sprintf("BEGIN; %s PRAGMA user_version = %d; COMMIT;", ddl, schemaVersion)); err != nil {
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
