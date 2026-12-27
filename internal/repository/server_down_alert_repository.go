package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ServerDownMessage is one posted copy of a server-down alert. Staff marks the staff alerts
// channel; the other copy is the owner's DM.
type ServerDownMessage struct {
	Channel string `json:"channel"`
	Message string `json:"message"`
	Staff   bool   `json:"staff"`
}

// ServerDownAlert is the open server-down alert of one game server.
type ServerDownAlert struct {
	DownSince time.Time
	Messages  []ServerDownMessage
}

// ServerDownAlertRepository keeps open server-down alerts (migration 0162,
// docs/SERVER_DOWN_ALERT.md).
type ServerDownAlertRepository struct{ pool *pgxpool.Pool }

func NewServerDownAlertRepository(pool *pgxpool.Pool) *ServerDownAlertRepository {
	return &ServerDownAlertRepository{pool: pool}
}

// Open returns the server's open alert, or nil.
func (r *ServerDownAlertRepository) Open(ctx context.Context, serverID int64) (*ServerDownAlert, error) {
	var a ServerDownAlert
	var messages []byte
	err := r.pool.QueryRow(ctx, `SELECT down_since, messages FROM server_down_alerts WHERE server_id=$1`, serverID).Scan(&a.DownSince, &messages)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(messages, &a.Messages); err != nil {
		return nil, err
	}
	return &a, nil
}

// Save records the server's open alert.
func (r *ServerDownAlertRepository) Save(ctx context.Context, serverID int64, a ServerDownAlert) error {
	if a.Messages == nil {
		a.Messages = []ServerDownMessage{}
	}
	messages, err := json.Marshal(a.Messages)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO server_down_alerts(server_id, down_since, messages) VALUES($1,$2,$3::jsonb)
ON CONFLICT (server_id) DO UPDATE SET down_since=EXCLUDED.down_since, messages=EXCLUDED.messages, alerted_at=NOW()`, serverID, a.DownSince, string(messages))
	return err
}

// Close forgets the server's alert: the server is back.
func (r *ServerDownAlertRepository) Close(ctx context.Context, serverID int64) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM server_down_alerts WHERE server_id=$1`, serverID)
	return err
}
