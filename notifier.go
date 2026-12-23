package main

import (
	"context"
	"fmt"
	"log/slog"

	"maunium.net/go/mautrix/id"
)

// failure describes the latest log of a package, when it contains an error.
type failure struct {
	attrPath string
	date     string
	url      string
}

// notifier tells the subscribers of a package that its update failed.
type notifier interface {
	// notify is called once for each new failure.
	notify(context.Context, failure)
}

// Populated by main, according to which notifiers are configured.
var notifiers []notifier

// matrixNotifier sends each failure to the Matrix rooms that are subscribed to the package.
type matrixNotifier struct{}

func (matrixNotifier) notify(ctx context.Context, f failure) {
	// - find all subscribers for package
	// - send message in respective room
	// - if we're not in that room, drop from db of subs?
	rows, err := clients.db.QueryContext(ctx, "SELECT roomid FROM subscriptions WHERE attr_path = ?", f.attrPath)
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	roomIDs := make([]string, 0)
	for rows.Next() {
		var roomID string
		if err := rows.Scan(&roomID); err != nil {
			panic(err)
		}
		roomIDs = append(roomIDs, roomID)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}

	for _, roomID := range roomIDs {
		slog.Info("notifying subscriber", "roomid", roomID)
		s := fmt.Sprintf("New build error for package `%s`: %s", f.attrPath, f.url)
		if _, err := h.sender(ctx, s, id.RoomID(roomID)); err != nil {
			// TODO check if we're not in room, in that case remove sub
			slog.Error(err.Error())
		}
	}
}
