//go:build integration

package repository

import (
	"context"
	"testing"
	"time"
)

func TestServerDownAlertIsKeptUntilClosed(t *testing.T) {
	w := newLocationWorld(t)
	ctx := context.Background()
	r := NewServerDownAlertRepository(w.db.Pool)
	if a, err := r.Open(ctx, w.serverID); err != nil || a != nil {
		t.Fatalf("nothing open: %+v %v", a, err)
	}
	since := time.Date(2026, 12, 27, 21, 34, 43, 123456000, time.UTC)
	want := []ServerDownMessage{{Channel: "10", Message: "11", Staff: true}, {Channel: "20", Message: "21"}}
	if err := r.Save(ctx, w.serverID, ServerDownAlert{DownSince: since.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := r.Save(ctx, w.serverID, ServerDownAlert{DownSince: since, Messages: want}); err != nil {
		t.Fatal(err)
	}
	a, err := r.Open(ctx, w.serverID)
	if err != nil || a == nil || !a.DownSince.Equal(since) || len(a.Messages) != 2 || a.Messages[0] != want[0] || a.Messages[1] != want[1] {
		t.Fatalf("open: %+v %v", a, err)
	}
	if err := r.Close(ctx, w.serverID); err != nil {
		t.Fatal(err)
	}
	if a, err := r.Open(ctx, w.serverID); err != nil || a != nil {
		t.Fatalf("closed: %+v %v", a, err)
	}
	// A server with an open alert can still be removed.
	if err := r.Save(ctx, w.serverID, ServerDownAlert{DownSince: since}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Pool.Exec(ctx, `DELETE FROM game_servers WHERE id=$1`, w.serverID); err != nil {
		t.Fatal(err)
	}
}
