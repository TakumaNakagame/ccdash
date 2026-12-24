package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// The outbox (docs/decisions/0021 §6): messages this machine's sessions
// wrote to a session on another machine that couldn't be reached. The
// collector sends them once it can (server/outbox.go). Never deleted by
// code, like the inbox (messages.go).

const outboxCols = `id, uid, from_session, from_ref, to_ref, to_session, to_host, text, created_at, COALESCE(done_at,0), state, error`

func (d *DB) queryOutbox(ctx context.Context, q string, args ...any) ([]model.OutMessage, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT `+outboxCols+` FROM outbox `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.OutMessage{}
	for rows.Next() {
		var m model.OutMessage
		var at, done int64
		if err := rows.Scan(&m.ID, &m.UID, &m.FromSession, &m.FromRef, &m.ToRef, &m.ToSession, &m.ToHost, &m.Text, &at, &done, &m.State, &m.Error); err != nil {
			return nil, err
		}
		m.CreatedAt = time.UnixMilli(at).UTC()
		if done > 0 {
			m.DoneAt = time.UnixMilli(done).UTC()
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// InsertOutMessage keeps a message until its machine can be reached. The
// caller redacts m.Text.
func (d *DB) InsertOutMessage(ctx context.Context, m model.OutMessage) (int64, error) {
	at := m.CreatedAt
	if at.IsZero() {
		at = time.Now()
	}
	res, err := d.sql.ExecContext(ctx, `INSERT INTO outbox (uid, from_session, from_ref, to_ref, to_session, to_host, text, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, m.UID, m.FromSession, m.FromRef, m.ToRef, m.ToSession, m.ToHost, m.Text, at.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// PendingOutMessages returns what still has to be sent, oldest first.
func (d *DB) PendingOutMessages(ctx context.Context) ([]model.OutMessage, error) {
	return d.queryOutbox(ctx, `WHERE state = '' ORDER BY id`)
}

// SentBy returns the outbox rows of one session, oldest first.
func (d *DB) SentBy(ctx context.Context, sessionID string) ([]model.OutMessage, error) {
	return d.queryOutbox(ctx, `WHERE from_session = ? ORDER BY id`, sessionID)
}

// FinishOutMessage ends a pending row: model.OutSent, or model.OutFailed
// with why.
func (d *DB) FinishOutMessage(ctx context.Context, id int64, state, why string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE outbox SET state = ?, error = ?, done_at = ? WHERE id = ? AND state = ''`,
		state, why, time.Now().UnixMilli(), id)
	return err
}

// TakeFailedOutMessages returns a session's messages that could not be
// delivered and that it has not been told about yet, and marks them told.
func (d *DB) TakeFailedOutMessages(ctx context.Context, sessionID string) ([]model.OutMessage, error) {
	ms, err := d.queryOutbox(ctx, `WHERE from_session = ? AND state = ? AND told_at IS NULL ORDER BY id`, sessionID, model.OutFailed)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if _, err := d.sql.ExecContext(ctx, `UPDATE outbox SET told_at = ? WHERE id = ?`, time.Now().UnixMilli(), m.ID); err != nil {
			return nil, err
		}
	}
	return ms, nil
}

// MessageByUID finds a message already taken from this sender under uid, so
// one sent again after a lost answer isn't delivered twice.
func (d *DB) MessageByUID(ctx context.Context, sessionID, from, uid string) (model.Message, bool, error) {
	var id int64
	err := d.sql.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND from_session = ? AND uid = ?`, sessionID, from, uid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Message{}, false, nil
	}
	if err != nil {
		return model.Message{}, false, err
	}
	return d.Message(ctx, id)
}

// CountMessages is how many messages from sent to sessionID since then.
func (d *DB) CountMessages(ctx context.Context, sessionID, from string, since time.Time) (int, error) {
	var n int
	err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND from_session = ? AND created_at >= ?`,
		sessionID, from, since.UnixMilli()).Scan(&n)
	return n, err
}

// undelivered counts, per session, the messages still on their way: to it
// (the inbox) and from it (the outbox).
func (d *DB) undelivered(ctx context.Context) (map[string]int, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT session_id FROM messages WHERE delivered_at IS NULL
		UNION ALL SELECT from_session FROM outbox WHERE state = ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id]++
	}
	return out, rows.Err()
}
