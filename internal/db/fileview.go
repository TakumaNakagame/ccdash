package db

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// SetView records the file ccdash mcp's open_file showed from a session
// (docs/decisions/0012-file-viewer.md). The path has been checked against
// the session's cwd by the caller (internal/fileview); only the latest
// call is kept.
func (d *DB) SetView(ctx context.Context, sessionID string, v model.FileView) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	res, err := d.sql.ExecContext(ctx, `UPDATE sessions SET file_view = ? WHERE session_id = ?`, string(b), sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no session %q", sessionID)
	}
	return nil
}

func parseView(s string) *model.FileView {
	if s == "" {
		return nil
	}
	var v model.FileView
	if json.Unmarshal([]byte(s), &v) != nil || v.Path == "" {
		return nil
	}
	return &v
}
