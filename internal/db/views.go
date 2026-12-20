package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/views"
)

// This machine's copy of the Views (internal/views), tombstones included.
// The hub keeps the copies of every machine in step (PUT /api/views).

func loadViews(ctx context.Context, tx *sql.Tx) ([]views.View, error) {
	rows, err := tx.QueryContext(ctx, `SELECT doc FROM views ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []views.View{}
	for rows.Next() {
		var doc string
		var v views.View
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(doc), &v) == nil {
			out = append(out, v)
		}
	}
	return out, rows.Err()
}

func saveViews(ctx context.Context, tx *sql.Tx, vs []views.View) error {
	for _, v := range vs {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO views (id, doc) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET doc = excluded.doc`, v.ID, string(b)); err != nil {
			return err
		}
	}
	return nil
}

var errViewsSame = errors.New("unchanged")

// changeViews runs fn over the list in one transaction; errViewsSame keeps
// it as it is.
func (d *DB) changeViews(ctx context.Context, fn func([]views.View) ([]views.View, error)) ([]views.View, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cur, err := loadViews(ctx, tx)
	if err != nil {
		return nil, err
	}
	next, err := fn(cur)
	if errors.Is(err, errViewsSame) {
		return cur, nil
	}
	if err != nil {
		return nil, err
	}
	if err := saveViews(ctx, tx, next); err != nil {
		return nil, err
	}
	return next, tx.Commit()
}

// Views returns every View, deleted ones included (views.Live drops them).
func (d *DB) Views(ctx context.Context) ([]views.View, error) {
	return d.changeViews(ctx, func([]views.View) ([]views.View, error) { return nil, errViewsSame })
}

// MergeViews brings another copy of the list in and returns the result.
func (d *DB) MergeViews(ctx context.Context, in []views.View) ([]views.View, error) {
	return d.changeViews(ctx, func(cur []views.View) ([]views.View, error) {
		next, changed := views.Merge(cur, in)
		if !changed {
			return nil, errViewsSame
		}
		return next, nil
	})
}

// PutView saves one edit: a new View (no id), a changed or a deleted one.
func (d *DB) PutView(ctx context.Context, v views.View) (views.View, error) {
	_, err := d.changeViews(ctx, func(cur []views.View) (next []views.View, err error) {
		next, v, err = views.Put(cur, v, time.Now())
		return next, err
	})
	return v, err
}
