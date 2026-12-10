package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// Outside senders (docs/decisions/0013-external-senders.md). The registry
// is written only by `ccdash sender` on this machine (add / rotate /
// remove) and, for label and colour, by the operator in the portal.

// ErrNoSender: no sender by that name.
var ErrNoSender = errors.New("no such sender")

// AddSender registers a sender with the hash of its token.
func (d *DB) AddSender(ctx context.Context, s model.Sender, tokenHash string) error {
	_, err := d.sql.ExecContext(ctx, `INSERT INTO senders (name, label, color, token_hash, created_at) VALUES (?, ?, ?, ?, ?)`,
		s.Name, s.Label, s.Color, tokenHash, time.Now().UnixMilli())
	return err
}

// RotateSender replaces a sender's token hash.
func (d *DB) RotateSender(ctx context.Context, name, tokenHash string) error {
	return d.oneSender(d.sql.ExecContext(ctx, `UPDATE senders SET token_hash = ? WHERE name = ?`, tokenHash, name))
}

// RemoveSender deletes a sender; its token stops working at once. What it
// typed stays recorded (ext_inputs keeps its label and colour).
func (d *DB) RemoveSender(ctx context.Context, name string) error {
	return d.oneSender(d.sql.ExecContext(ctx, `DELETE FROM senders WHERE name = ?`, name))
}

// SetSenderLook changes a sender's label and / or colour ("" = keep).
func (d *DB) SetSenderLook(ctx context.Context, name, label, color string) error {
	return d.oneSender(d.sql.ExecContext(ctx, `UPDATE senders SET label = COALESCE(NULLIF(?, ''), label), color = COALESCE(NULLIF(?, ''), color) WHERE name = ?`,
		label, color, name))
}

func (d *DB) oneSender(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoSender
	}
	return nil
}

const senderCols = `name, label, color, created_at, COALESCE(last_used_at, 0), COALESCE(children_seen_at, 0)`

func scanSender(sc interface{ Scan(...any) error }) (model.Sender, error) {
	var s model.Sender
	var at, used, seen int64
	if err := sc.Scan(&s.Name, &s.Label, &s.Color, &at, &used, &seen); err != nil {
		return s, err
	}
	s.CreatedAt = time.UnixMilli(at).UTC()
	if used > 0 {
		s.LastUsedAt = time.UnixMilli(used).UTC()
	}
	if seen > 0 {
		s.ChildrenSeenAt = time.UnixMilli(seen).UTC()
	}
	return s, nil
}

// ListSenders returns every sender by name.
func (d *DB) ListSenders(ctx context.Context) ([]model.Sender, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT `+senderCols+` FROM senders ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Sender{}
	for rows.Next() {
		s, err := scanSender(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SenderByToken finds the sender whose token hashes to tokenHash and
// stamps it as used.
func (d *DB) SenderByToken(ctx context.Context, tokenHash string) (model.Sender, bool, error) {
	s, err := scanSender(d.sql.QueryRowContext(ctx, `SELECT `+senderCols+` FROM senders WHERE token_hash = ?`, tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	_, _ = d.sql.ExecContext(ctx, `UPDATE senders SET last_used_at = ? WHERE name = ?`, time.Now().UnixMilli(), s.Name)
	return s, true, nil
}

// SetSenderChildrenSeen stamps when the sender last listed its children
// (ccdash mcp --sender's my_sessions; never moves back).
func (d *DB) SetSenderChildrenSeen(ctx context.Context, name string, at time.Time) error {
	return d.oneSender(d.sql.ExecContext(ctx, `UPDATE senders SET children_seen_at = MAX(COALESCE(children_seen_at, 0), ?) WHERE name = ?`, at.UnixMilli(), name))
}

// InsertExtInput records a text a sender typed. The caller redacts Text.
func (d *DB) InsertExtInput(ctx context.Context, in model.ExtInput) (int64, error) {
	at := in.DeliveredAt
	if at.IsZero() {
		at = time.Now()
	}
	res, err := d.sql.ExecContext(ctx, `INSERT INTO ext_inputs (session_id, sender, label, color, ref, text, delivered_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.SessionID, in.Sender, in.Label, in.Color, in.Ref, in.Text, at.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const extInputCols = `id, session_id, sender, label, color, ref, text, delivered_at, COALESCE(entry_uuid, '')`

func (d *DB) queryExtInputs(ctx context.Context, q string, args ...any) ([]model.ExtInput, error) {
	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ExtInput{}
	for rows.Next() {
		var in model.ExtInput
		var at int64
		if err := rows.Scan(&in.ID, &in.SessionID, &in.Sender, &in.Label, &in.Color, &in.Ref, &in.Text, &at, &in.EntryUUID); err != nil {
			return nil, err
		}
		in.DeliveredAt = time.UnixMilli(at).UTC()
		out = append(out, in)
	}
	return out, rows.Err()
}

// ExtInputByRef returns what sender already typed under ref ("" never
// matches): a retried delivery is answered from it.
func (d *DB) ExtInputByRef(ctx context.Context, sender, ref string) (model.ExtInput, bool, error) {
	if ref == "" {
		return model.ExtInput{}, false, nil
	}
	ins, err := d.queryExtInputs(ctx, `SELECT `+extInputCols+` FROM ext_inputs WHERE sender = ? AND ref = ?`, sender, ref)
	if err != nil || len(ins) == 0 {
		return model.ExtInput{}, false, err
	}
	return ins[0], true, nil
}

// SessionExtInputs returns what senders typed into one session, oldest
// first.
func (d *DB) SessionExtInputs(ctx context.Context, sessionID string) ([]model.ExtInput, error) {
	return d.queryExtInputs(ctx, `SELECT `+extInputCols+` FROM ext_inputs WHERE session_id = ? ORDER BY id`, sessionID)
}

// UnlinkedExtInputs returns the inputs delivered since `since` whose
// transcript entry has not been found yet, oldest first.
func (d *DB) UnlinkedExtInputs(ctx context.Context, since time.Time) ([]model.ExtInput, error) {
	return d.queryExtInputs(ctx, `SELECT `+extInputCols+` FROM ext_inputs WHERE entry_uuid IS NULL AND delivered_at >= ? ORDER BY id`, since.UnixMilli())
}

// LinkExtInput records the transcript entry an input became.
func (d *DB) LinkExtInput(ctx context.Context, id int64, uuid string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE ext_inputs SET entry_uuid = ? WHERE id = ? AND entry_uuid IS NULL`, uuid, id)
	return err
}
