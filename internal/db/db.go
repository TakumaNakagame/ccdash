package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/views"
)

type DB struct {
	sql *conn
}

func Open(path string) (*DB, error) {
	// synchronous(NORMAL): in WAL mode a commit no longer waits for an
	// fsync (the checkpoint still does). The database can't be corrupted by
	// a crash; a power cut may lose the last commits — hook events from the
	// last moment. It halved the time a hook takes.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)&_pragma=synchronous(NORMAL)", path)
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := sqldb.Ping(); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	d := &DB{sql: newConn(sqldb)}
	if err := d.migrate(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DB) Close() error { return d.sql.Close() }

func (d *DB) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS sessions (
			session_id TEXT PRIMARY KEY,
			cwd TEXT NOT NULL,
			repo TEXT,
			branch TEXT,
			commit_hash TEXT,
			wrapper_pid INTEGER,
			proc_pid INTEGER,
			pane TEXT,
			tmux_pane TEXT,
			tmux_session TEXT,
			transcript_path TEXT,
			model TEXT,
			title TEXT,
			custom_title TEXT,
			archived INTEGER NOT NULL DEFAULT 0,
			favorite INTEGER NOT NULL DEFAULT 0,
			first_seen INTEGER NOT NULL,
			last_seen INTEGER NOT NULL,
			status TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			ts INTEGER NOT NULL,
			event_type TEXT NOT NULL,
			tool TEXT,
			summary TEXT,
			payload TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_events_session_ts ON events(session_id, ts)`,
		`CREATE TABLE IF NOT EXISTS approvals (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			ts INTEGER NOT NULL,
			tool TEXT NOT NULL,
			tool_use_id TEXT,
			tool_input TEXT NOT NULL,
			status TEXT NOT NULL,
			reason TEXT,
			decided_at INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_approvals_session ON approvals(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status)`,
		`CREATE TABLE IF NOT EXISTS projects (
			name TEXT PRIMARY KEY,
			color TEXT,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		// What each started session was asked to do (briefs.go). Never
		// deleted by code.
		`CREATE TABLE IF NOT EXISTS briefs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT,
			pty_key TEXT,
			parent TEXT,
			project TEXT,
			cwd TEXT,
			text TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_briefs_session ON briefs(session_id)`,
		// Messages one session sent another (messages.go): the inbox the
		// collector delivers from. Never deleted by code.
		`CREATE TABLE IF NOT EXISTS messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			from_session TEXT,
			from_ref TEXT,
			from_host TEXT,
			text TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			delivered_at INTEGER,
			how TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_pending ON messages(delivered_at) WHERE delivered_at IS NULL`,
		// Messages to a session on a machine that couldn't be reached
		// (outbox.go): sent by the collector once it can. Never deleted by
		// code.
		`CREATE TABLE IF NOT EXISTS outbox (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			uid TEXT NOT NULL,
			from_session TEXT NOT NULL,
			from_ref TEXT NOT NULL DEFAULT '',
			to_ref TEXT NOT NULL DEFAULT '',
			to_session TEXT NOT NULL DEFAULT '',
			to_host TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			done_at INTEGER,
			state TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			told_at INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_outbox_pending ON outbox(from_session) WHERE state = ''`,
		// Outside senders (senders.go, docs/decisions/0013): who may type
		// into a hosted session as the operator, and what each one typed.
		// Only the token's hash is kept. Never deleted by code but by
		// `ccdash sender remove`.
		`CREATE TABLE IF NOT EXISTS senders (
			name TEXT PRIMARY KEY,
			label TEXT NOT NULL,
			color TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at INTEGER NOT NULL,
			last_used_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS ext_inputs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			sender TEXT NOT NULL,
			label TEXT NOT NULL,
			color TEXT NOT NULL,
			ref TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL,
			delivered_at INTEGER NOT NULL,
			entry_uuid TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ext_inputs_session ON ext_inputs(session_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_ext_inputs_ref ON ext_inputs(sender, ref) WHERE ref != ''`,
		// Automated runs ccdash must never list (ignore.go).
		`CREATE TABLE IF NOT EXISTS ignored_sessions (
			session_id TEXT PRIMARY KEY,
			at INTEGER NOT NULL
		)`,
		// The Views (views.go): one JSON document each, deleted ones kept
		// as tombstones for the sync between machines.
		`CREATE TABLE IF NOT EXISTS views (
			id TEXT PRIMARY KEY,
			doc TEXT NOT NULL
		)`,
	}
	for _, s := range stmts {
		if _, err := d.sql.Exec(s); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	// Add columns to existing databases. ALTER TABLE ADD COLUMN errors when
	// the column already exists; we ignore those since the create-table above
	// already covers fresh installs.
	for _, alter := range []string{
		`ALTER TABLE sessions ADD COLUMN proc_pid INTEGER`,
		`ALTER TABLE sessions ADD COLUMN pane TEXT`,
		`ALTER TABLE sessions ADD COLUMN title TEXT`,
		`ALTER TABLE sessions ADD COLUMN custom_title TEXT`,
		`ALTER TABLE sessions ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN favorite INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN summary TEXT`,
		`ALTER TABLE sessions ADD COLUMN summary_status TEXT`,
		`ALTER TABLE sessions ADD COLUMN summary_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN user_tab TEXT`,
		`ALTER TABLE sessions ADD COLUMN user_group TEXT`,
		`ALTER TABLE approvals ADD COLUMN tool_use_id TEXT`,
		`ALTER TABLE sessions ADD COLUMN account TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN num INTEGER`,
		`ALTER TABLE sessions ADD COLUMN gen_title TEXT`,
		`ALTER TABLE sessions ADD COLUMN gen_title_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN title_status TEXT`,
		`ALTER TABLE sessions ADD COLUMN attention TEXT`,
		`ALTER TABLE sessions ADD COLUMN attention_reason TEXT`,
		`ALTER TABLE sessions ADD COLUMN attention_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN color TEXT`,
		`ALTER TABLE sessions ADD COLUMN project TEXT`,
		`ALTER TABLE sessions ADD COLUMN auto_archived INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE projects ADD COLUMN ord INTEGER`,
		`ALTER TABLE sessions ADD COLUMN favorite_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN last_activity INTEGER`,
		`ALTER TABLE sessions ADD COLUMN seen_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN later_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN grid_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN wait TEXT`,
		`ALTER TABLE sessions ADD COLUMN wait_note TEXT`,
		`ALTER TABLE sessions ADD COLUMN wait_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN wait_stopped INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN entrypoint TEXT`,
		`ALTER TABLE sessions ADD COLUMN origin TEXT`,
		`ALTER TABLE sessions ADD COLUMN parent TEXT`,
		`ALTER TABLE sessions ADD COLUMN parent_host TEXT`,
		`ALTER TABLE sessions ADD COLUMN children_seen_at INTEGER`,
		`ALTER TABLE projects ADD COLUMN brief TEXT`,
		`ALTER TABLE projects ADD COLUMN dir TEXT`,
		`ALTER TABLE briefs ADD COLUMN notes TEXT`,
		`ALTER TABLE briefs ADD COLUMN own_len INTEGER`,
		`ALTER TABLE sessions ADD COLUMN role TEXT`,
		`ALTER TABLE projects ADD COLUMN orchestrator TEXT`,
		`ALTER TABLE projects ADD COLUMN orchestrator_model TEXT`,
		`ALTER TABLE projects ADD COLUMN orchestrator_effort TEXT`,
		`ALTER TABLE sessions ADD COLUMN file_view TEXT`,
		`ALTER TABLE senders ADD COLUMN children_seen_at INTEGER`,
		`ALTER TABLE sessions ADD COLUMN agent TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN base_dir TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE messages ADD COLUMN uid TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := d.sql.Exec(alter); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("migrate alter: %w", err)
		}
	}
	if _, err := d.sql.Exec(`CREATE INDEX IF NOT EXISTS idx_approvals_tool_use ON approvals(tool_use_id) WHERE tool_use_id IS NOT NULL`); err != nil {
		// Partial index syntax may be unsupported; ignore.
	}
	// One-shot cleanup: earlier builds let summary-spawned `claude -p`
	// invocations register as full sessions (because they inherited our
	// own hooks). Wipe any rows that match that pattern so the dashboard
	// list is clean after upgrade.
	if _, err := d.sql.Exec(`DELETE FROM sessions WHERE title LIKE '[ccdash:summary]%' OR custom_title LIKE '[ccdash:summary]%'`); err != nil {
		return fmt.Errorf("cleanup ccdash:summary sessions: %w", err)
	}
	// Migrate the legacy `user_tab` column into `user_group`. The column
	// was renamed for terminology — "group" is the conceptual bucket; the
	// tab strip is the UI rendering. We copy values once, then keep the
	// dormant column around so a downgrade still finds its data. Idempotent
	// thanks to the IS NULL guard.
	if _, err := d.sql.Exec(`UPDATE sessions SET user_group = user_tab WHERE (user_group IS NULL OR user_group = '') AND user_tab IS NOT NULL AND user_tab <> ''`); err != nil {
		return fmt.Errorf("migrate user_tab → user_group: %w", err)
	}
	// Projects without a display order take one by creation, newest first
	// (lower ord = nearer the newest end of the list).
	if _, err := d.sql.Exec(`UPDATE projects SET ord = -created_at WHERE ord IS NULL`); err != nil {
		return fmt.Errorf("migrate project order: %w", err)
	}
	// Pins (the favorite flag) made before favorite_at existed keep their
	// relative order by number.
	if _, err := d.sql.Exec(`UPDATE sessions SET favorite_at = COALESCE(num, 0) WHERE favorite = 1 AND favorite_at IS NULL`); err != nil {
		return fmt.Errorf("migrate pin order: %w", err)
	}
	// Rows from before seen_at count as seen now, so an upgrade doesn't
	// light up every session as NEW.
	if _, err := d.sql.Exec(`UPDATE sessions SET seen_at = CAST(strftime('%s','now') AS INTEGER) WHERE seen_at IS NULL`); err != nil {
		return fmt.Errorf("migrate seen_at: %w", err)
	}
	// Archived rows ask for nothing (SetArchived; rows from before it).
	if _, err := d.sql.Exec(`UPDATE sessions SET attention = '', attention_reason = '' WHERE archived = 1 AND COALESCE(attention,'') <> ''`); err != nil {
		return fmt.Errorf("clear archived attention: %w", err)
	}
	if err := d.backfillNums(); err != nil {
		return fmt.Errorf("backfill session numbers: %w", err)
	}
	if _, err := d.sql.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_num ON sessions(num)`); err != nil {
		return fmt.Errorf("migrate num index: %w", err)
	}
	return d.migrateTasks()
}

// backfillNums gives every row without a num the next numbers in
// first-seen order, so pre-existing sessions get stable "#N" handles in the
// order they appeared. New rows get theirs at insert (upsertSession).
// Idempotent: only NULL rows are touched.
func (d *DB) backfillNums() error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var next int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(num), 0) FROM sessions`).Scan(&next); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT session_id FROM sessions WHERE num IS NULL ORDER BY first_seen, rowid`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		next++
		if _, err := tx.Exec(`UPDATE sessions SET num = ? WHERE session_id = ?`, next, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpsertSession inserts or merges a session row. last_seen only moves
// forward (MAX), so a late or stale writer can't rewind it.
func (d *DB) UpsertSession(ctx context.Context, s *model.Session) error {
	return d.upsertSession(ctx, s, lastSeenMax)
}

// UpsertSessionKeepLastSeen merges metadata without touching an existing
// row's last_seen (a new row still gets s.LastSeen, or now).
func (d *DB) UpsertSessionKeepLastSeen(ctx context.Context, s *model.Session) error {
	return d.upsertSession(ctx, s, lastSeenKeep)
}

// UpsertDiscoveredSession is UpsertSession for the discovery loop, whose
// last_seen (the transcript's last prompt time) is authoritative: it
// overwrites instead of taking the MAX, so a timestamp bumped by some
// earlier, looser rule converges back to the real prompt time.
func (d *DB) UpsertDiscoveredSession(ctx context.Context, s *model.Session) error {
	return d.upsertSession(ctx, s, lastSeenSet)
}

// headlessClassifyWindow bounds which existing rows a late headless
// classification may still file away: ones made this recently (by a hook
// that didn't know the entrypoint), not rows from before the rule.
const headlessClassifyWindow = time.Hour

// lastSeenMode picks how an upsert treats an existing row's last_seen.
type lastSeenMode int

const (
	lastSeenMax  lastSeenMode = iota // only move forward
	lastSeenSet                      // overwrite
	lastSeenKeep                     // leave as is
)

func (d *DB) upsertSession(ctx context.Context, s *model.Session, mode lastSeenMode) error {
	now := time.Now().UTC()
	if s.FirstSeen.IsZero() {
		s.FirstSeen = now
	}
	if s.LastSeen.IsZero() {
		s.LastSeen = now
	}
	hide := 0
	if s.HideHeadless && model.Headless(s.Entrypoint) {
		hide = 1
	}
	recent := now.Add(-headlessClassifyWindow).Unix()
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO sessions (session_id, cwd, repo, branch, commit_hash,
		                     wrapper_pid, proc_pid, pane,
		                     tmux_pane, tmux_session, transcript_path, model, title,
		                     first_seen, last_seen, status, account, num,
		                     last_activity, seen_at, entrypoint, archived, auto_archived, agent)
		VALUES (?, ?, ?, ?, ?,  ?, ?, ?,  ?, ?, ?, ?, ?,  ?, ?, ?, ?,
		        (SELECT COALESCE(MAX(num), 0) + 1 FROM sessions),
		        NULLIF(?, 0), ?, NULLIF(?, ''), ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			cwd = COALESCE(NULLIF(excluded.cwd,''), sessions.cwd),
			repo = COALESCE(NULLIF(excluded.repo,''), sessions.repo),
			branch = COALESCE(NULLIF(excluded.branch,''), sessions.branch),
			commit_hash = COALESCE(NULLIF(excluded.commit_hash,''), sessions.commit_hash),
			wrapper_pid = COALESCE(NULLIF(excluded.wrapper_pid,0), sessions.wrapper_pid),
			proc_pid = excluded.proc_pid,
			pane = excluded.pane,
			tmux_pane = COALESCE(NULLIF(excluded.tmux_pane,''), sessions.tmux_pane),
			tmux_session = COALESCE(NULLIF(excluded.tmux_session,''), sessions.tmux_session),
			transcript_path = COALESCE(NULLIF(excluded.transcript_path,''), sessions.transcript_path),
			model = COALESCE(NULLIF(excluded.model,''), sessions.model),
			title = COALESCE(NULLIF(excluded.title,''), sessions.title),
			last_seen = CASE ? WHEN 1 THEN excluded.last_seen WHEN 2 THEN sessions.last_seen ELSE MAX(excluded.last_seen, sessions.last_seen) END,
			status = excluded.status,
			account = COALESCE(NULLIF(excluded.account,''), sessions.account),
			last_activity = MAX(COALESCE(excluded.last_activity,0), COALESCE(sessions.last_activity,0)),
			entrypoint = COALESCE(NULLIF(excluded.entrypoint,''), sessions.entrypoint),
			agent = COALESCE(NULLIF(excluded.agent,''), sessions.agent),
			-- Headless (claude -p): filed as auto-archived when first seen to
			-- be headless — at insert, or here for a row a hook made before
			-- the entrypoint was known (an older hook.sh). Recent rows only,
			-- so rows from before this rule stay as they are. While it stays
			-- headless, running doesn't unarchive it; an interactive resume
			-- (entrypoint "cli") does, like any auto-archived row.
			archived = CASE
			    WHEN ? = 1 AND COALESCE(sessions.entrypoint,'') = '' AND sessions.archived = 0
			         AND sessions.first_seen >= ? THEN 1
			    WHEN COALESCE(sessions.auto_archived,0) = 1
			         AND COALESCE(NULLIF(excluded.entrypoint,''), sessions.entrypoint, '') NOT LIKE 'sdk-%'
			         AND (excluded.status IN ('active','idle') OR excluded.last_seen > sessions.last_seen)
			        THEN 0 ELSE sessions.archived END,
			auto_archived = CASE
			    WHEN ? = 1 AND COALESCE(sessions.entrypoint,'') = '' AND sessions.archived = 0
			         AND sessions.first_seen >= ? THEN 1
			    WHEN COALESCE(sessions.auto_archived,0) = 1
			         AND COALESCE(NULLIF(excluded.entrypoint,''), sessions.entrypoint, '') NOT LIKE 'sdk-%'
			         AND (excluded.status IN ('active','idle') OR excluded.last_seen > sessions.last_seen)
			        THEN 0 ELSE sessions.auto_archived END
	`,
		s.SessionID, s.Cwd, s.Repo, s.Branch, s.Commit,
		s.WrapperPID, s.ProcPID, s.Pane,
		s.TmuxPane, s.TmuxSession, s.TranscriptPath, s.Model, s.Title,
		s.FirstSeen.Unix(), s.LastSeen.Unix(), string(s.Status), s.Account,
		unixOrZero(s.LastActivity), now.Unix(), s.Entrypoint, hide, hide, s.Agent,
		int(mode),
		hide, recent, hide, recent,
	)
	return err
}

func (d *DB) TouchSession(ctx context.Context, sessionID string, status model.SessionStatus) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET last_seen = ?, status = ?,
		archived = CASE WHEN COALESCE(auto_archived,0) = 1 THEN 0 ELSE archived END, auto_archived = 0
		WHERE session_id = ?`,
		time.Now().UTC().Unix(), string(status), sessionID)
	return err
}

func (d *DB) AppendEvent(ctx context.Context, e *model.Event) (int64, error) {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	if len(e.Payload) == 0 {
		e.Payload = json.RawMessage("{}")
	}
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO events (session_id, ts, event_type, tool, summary, payload)
		VALUES (?, ?, ?, ?, ?, ?)
	`, e.SessionID, e.Timestamp.Unix(), string(e.EventType), e.Tool, e.Summary, string(e.Payload))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) InsertApproval(ctx context.Context, a *model.Approval) (int64, error) {
	if a.Timestamp.IsZero() {
		a.Timestamp = time.Now().UTC()
	}
	if len(a.ToolInput) == 0 {
		a.ToolInput = json.RawMessage("{}")
	}
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO approvals (session_id, ts, tool, tool_use_id, tool_input, status, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, a.SessionID, a.Timestamp.Unix(), a.Tool, a.ToolUseID, string(a.ToolInput), string(a.Status), a.Reason)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) UpdateApprovalStatus(ctx context.Context, id int64, status model.ApprovalStatus, reason string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE approvals SET status = ?, reason = ?, decided_at = ? WHERE id = ?
	`, string(status), reason, time.Now().UTC().Unix(), id)
	return err
}

// ResolvePendingByToolUseID closes any pending approval whose tool_use_id
// matches. PermissionRequest hooks don't carry a tool_use_id today, so this
// is best-effort; ResolveOldestPendingForTool is the fallback that actually
// fires for most cases.
func (d *DB) ResolvePendingByToolUseID(ctx context.Context, sessionID, toolUseID string, status model.ApprovalStatus) error {
	if toolUseID == "" {
		return nil
	}
	_, err := d.sql.ExecContext(ctx, `
		UPDATE approvals
		SET status = ?, decided_at = ?
		WHERE session_id = ? AND tool_use_id = ? AND status = 'pending'
	`, string(status), time.Now().UTC().Unix(), sessionID, toolUseID)
	return err
}

// ResolveOldestPendingForTool closes the single oldest pending approval that
// matches session_id + tool name. We call this from PostToolUse handlers as a
// fallback because PermissionRequest payloads don't include tool_use_id —
// matching by tool name is good enough in practice since approvals are
// processed FIFO by Claude.
func (d *DB) ResolveOldestPendingForTool(ctx context.Context, sessionID, tool string, status model.ApprovalStatus) error {
	if sessionID == "" || tool == "" {
		return nil
	}
	_, err := d.sql.ExecContext(ctx, `
		UPDATE approvals
		SET status = ?, decided_at = ?
		WHERE id = (
			SELECT id FROM approvals
			WHERE session_id = ? AND tool = ? AND status = 'pending'
			ORDER BY ts ASC LIMIT 1
		)
	`, string(status), time.Now().UTC().Unix(), sessionID, tool)
	return err
}

// MarkStalePendingTimeout flips pending approvals older than `age` to
// 'timeout'. We run this from the server's discovery loop so the dashboard
// doesn't accumulate phantom approvals when hooks land out of order or when
// Claude's own 30-second hook timeout has already elapsed.
func (d *DB) MarkStalePendingTimeout(ctx context.Context, age time.Duration) error {
	cutoff := time.Now().UTC().Add(-age).Unix()
	_, err := d.sql.ExecContext(ctx, `
		UPDATE approvals
		SET status = 'timeout', decided_at = ?
		WHERE status = 'pending' AND ts < ?
	`, time.Now().UTC().Unix(), cutoff)
	return err
}

// ListSessions returns sessions matching the archived flag. When archived is
// false you get the working set (pins first, most recently pinned first,
// then by last_seen DESC);
// when true you get the archive view ordered the same way.
func (d *DB) ListSessions(ctx context.Context, archived bool) ([]model.Session, error) {
	archivedInt := 0
	if archived {
		archivedInt = 1
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT s.session_id, s.cwd, COALESCE(s.repo,''), COALESCE(s.branch,''), COALESCE(s.commit_hash,''),
		       COALESCE(s.wrapper_pid,0), COALESCE(s.proc_pid,0), COALESCE(s.pane,''),
		       COALESCE(s.tmux_pane,''), COALESCE(s.tmux_session,''),
		       COALESCE(s.transcript_path,''), COALESCE(s.model,''),
		       COALESCE(s.title,''), COALESCE(s.custom_title,''), COALESCE(s.user_group,''),
		       COALESCE(s.archived,0), COALESCE(s.favorite,0), COALESCE(s.favorite_at,0),
		       COALESCE(s.project,''), COALESCE(p.color,''), COALESCE(p.ord,0),
		       s.first_seen, s.last_seen, s.status,
		       (SELECT COUNT(*) FROM approvals a WHERE a.session_id = s.session_id AND a.status = 'pending') AS pending,
		       COALESCE(s.account,''),
		       COALESCE(s.num,0), COALESCE(s.gen_title,''), COALESCE(s.gen_title_at,0), COALESCE(s.title_status,''),
		       COALESCE(s.attention,''), COALESCE(s.attention_reason,''), COALESCE(s.attention_at,0),
		       COALESCE(s.color,''), COALESCE(s.last_activity,0), COALESCE(s.seen_at,0), COALESCE(s.later_at,0), COALESCE(s.grid_at,0),
		       COALESCE(s.wait,''), COALESCE(s.wait_note,''), COALESCE(s.wait_at,0), COALESCE(s.origin,''),
		       COALESCE(s.parent,''), COALESCE(s.parent_host,''), COALESCE(s.children_seen_at,0),
		       COALESCE(s.role,''), COALESCE(s.file_view,''), s.agent, s.base_dir
		FROM sessions s LEFT JOIN projects p ON p.name = s.project
		WHERE COALESCE(s.archived,0) = ?
		ORDER BY COALESCE(s.favorite,0) DESC,
		         CASE WHEN COALESCE(s.favorite,0) = 1 THEN COALESCE(s.favorite_at,0) END DESC,
		         s.last_seen DESC
	`, archivedInt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Session
	for rows.Next() {
		var s model.Session
		var first, last, genAt, attAt, pinAt, actAt, seenAt, laterAt, gridAt, waitAt, kidsAt int64
		var status, fileView string
		var arch, fav int
		if err := rows.Scan(&s.SessionID, &s.Cwd, &s.Repo, &s.Branch, &s.Commit,
			&s.WrapperPID, &s.ProcPID, &s.Pane,
			&s.TmuxPane, &s.TmuxSession,
			&s.TranscriptPath, &s.Model,
			&s.Title, &s.CustomTitle, &s.UserGroup,
			&arch, &fav, &pinAt,
			&s.Project, &s.ProjectColor, &s.ProjectOrder,
			&first, &last, &status, &s.PendingCount, &s.Account,
			&s.Num, &s.GenTitle, &genAt, &s.TitleStatus,
			&s.Attention, &s.AttentionReason, &attAt, &s.ColorOverride, &actAt, &seenAt, &laterAt, &gridAt,
			&s.Wait, &s.WaitNote, &waitAt, &s.Origin,
			&s.Parent, &s.ParentHost, &kidsAt, &s.Role, &fileView, &s.Agent, &s.BaseDir); err != nil {
			return nil, err
		}
		finishAttention(&s, attAt)
		finishWait(&s, waitAt)
		s.View = parseView(fileView)
		if kidsAt > 0 {
			s.ChildrenSeenAt = time.UnixMilli(kidsAt).UTC()
		}
		finishSeen(&s, model.SessionStatus(status), actAt, seenAt)
		if laterAt > 0 {
			s.Later, s.LaterAt = true, time.UnixMilli(laterAt).UTC()
		}
		if gridAt > 0 {
			s.Grid, s.GridAt = true, time.UnixMilli(gridAt).UTC()
		}
		if genAt > 0 {
			s.GenTitleAt = time.Unix(genAt, 0).UTC()
		}
		s.FirstSeen = time.Unix(first, 0).UTC()
		s.LastSeen = time.Unix(last, 0).UTC()
		s.Status = model.SessionStatus(status)
		s.Archived = arch != 0
		s.Favorite = fav != 0
		if fav != 0 && pinAt > 0 {
			s.PinnedAt = time.UnixMilli(pinAt).UTC()
		}
		if fav != 0 && pinAt > 0 {
			s.PinnedAt = time.UnixMilli(pinAt).UTC()
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	waiting, err := d.undelivered(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Undelivered = waiting[out[i].SessionID]
		if err := d.fillWork(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fillWork sets TurnStartedAt / Tool / ToolSummary / ToolAt on an active
// session from its hook events: when the current turn's prompt came in,
// and the tool in flight (a pre_tool with no post_tool after it). Rows
// that aren't active, or machines without ccdash hooks, get nothing.
func (d *DB) fillWork(ctx context.Context, s *model.Session) error {
	if s.Status != model.StatusActive {
		return nil
	}
	var turn sql.NullInt64
	if err := d.sql.QueryRowContext(ctx, `
		SELECT MAX(ts) FROM events WHERE session_id = ? AND event_type = ?
	`, s.SessionID, string(model.EventUserPrompt)).Scan(&turn); err != nil {
		return err
	}
	if turn.Valid {
		s.TurnStartedAt = time.Unix(turn.Int64, 0).UTC()
	}
	var typ, tool, summary string
	var ts int64
	err := d.sql.QueryRowContext(ctx, `
		SELECT event_type, COALESCE(tool,''), COALESCE(summary,''), ts FROM events
		WHERE session_id = ? AND ts >= ? AND event_type IN (?, ?, ?, ?)
		ORDER BY ts DESC, id DESC LIMIT 1
	`, s.SessionID, turn.Int64, string(model.EventPreTool), string(model.EventPostTool),
		string(model.EventPostToolFailure), string(model.EventStop)).Scan(&typ, &tool, &summary, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if model.EventType(typ) == model.EventPreTool {
		s.Tool, s.ToolSummary, s.ToolAt = tool, summary, time.Unix(ts, 0).UTC()
	}
	return nil
}

// GetSession fetches a single session row by id. ok is false when no row
// matches — that's not an error condition, it's how callers like
// store.Local.Summarize and the server's transcript/summarize API handlers
// distinguish "no such session" (404/skip) from a hard DB failure.
func (d *DB) GetSession(ctx context.Context, sessionID string) (model.Session, bool, error) {
	row := d.sql.QueryRowContext(ctx, `
		SELECT s.session_id, s.cwd, COALESCE(s.repo,''), COALESCE(s.branch,''), COALESCE(s.commit_hash,''),
		       COALESCE(s.wrapper_pid,0), COALESCE(s.proc_pid,0), COALESCE(s.pane,''),
		       COALESCE(s.tmux_pane,''), COALESCE(s.tmux_session,''),
		       COALESCE(s.transcript_path,''), COALESCE(s.model,''),
		       COALESCE(s.title,''), COALESCE(s.custom_title,''), COALESCE(s.user_group,''),
		       COALESCE(s.archived,0), COALESCE(s.favorite,0), COALESCE(s.favorite_at,0),
		       COALESCE(s.project,''), COALESCE(p.color,''), COALESCE(p.ord,0),
		       s.first_seen, s.last_seen, s.status,
		       (SELECT COUNT(*) FROM approvals a WHERE a.session_id = s.session_id AND a.status = 'pending') AS pending,
		       COALESCE(s.account,''),
		       COALESCE(s.num,0), COALESCE(s.gen_title,''), COALESCE(s.gen_title_at,0), COALESCE(s.title_status,''),
		       COALESCE(s.attention,''), COALESCE(s.attention_reason,''), COALESCE(s.attention_at,0),
		       COALESCE(s.color,''), COALESCE(s.last_activity,0), COALESCE(s.seen_at,0), COALESCE(s.later_at,0), COALESCE(s.grid_at,0),
		       COALESCE(s.wait,''), COALESCE(s.wait_note,''), COALESCE(s.wait_at,0), COALESCE(s.origin,''),
		       COALESCE(s.parent,''), COALESCE(s.parent_host,''), COALESCE(s.children_seen_at,0),
		       COALESCE(s.role,''), COALESCE(s.file_view,''), s.agent, s.base_dir
		FROM sessions s LEFT JOIN projects p ON p.name = s.project
		WHERE s.session_id = ?
	`, sessionID)
	var s model.Session
	var first, last, genAt, attAt, pinAt, actAt, seenAt, laterAt, gridAt, waitAt, kidsAt int64
	var status, fileView string
	var arch, fav int
	err := row.Scan(&s.SessionID, &s.Cwd, &s.Repo, &s.Branch, &s.Commit,
		&s.WrapperPID, &s.ProcPID, &s.Pane,
		&s.TmuxPane, &s.TmuxSession,
		&s.TranscriptPath, &s.Model,
		&s.Title, &s.CustomTitle, &s.UserGroup,
		&arch, &fav, &pinAt,
		&s.Project, &s.ProjectColor, &s.ProjectOrder,
		&first, &last, &status, &s.PendingCount, &s.Account,
		&s.Num, &s.GenTitle, &genAt, &s.TitleStatus,
		&s.Attention, &s.AttentionReason, &attAt, &s.ColorOverride, &actAt, &seenAt, &laterAt, &gridAt,
		&s.Wait, &s.WaitNote, &waitAt, &s.Origin,
		&s.Parent, &s.ParentHost, &kidsAt, &s.Role, &fileView, &s.Agent, &s.BaseDir)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Session{}, false, nil
	}
	if err != nil {
		return model.Session{}, false, err
	}
	s.FirstSeen = time.Unix(first, 0).UTC()
	s.LastSeen = time.Unix(last, 0).UTC()
	s.Status = model.SessionStatus(status)
	s.Archived = arch != 0
	s.Favorite = fav != 0
	if genAt > 0 {
		s.GenTitleAt = time.Unix(genAt, 0).UTC()
	}
	finishAttention(&s, attAt)
	finishWait(&s, waitAt)
	s.View = parseView(fileView)
	if kidsAt > 0 {
		s.ChildrenSeenAt = time.UnixMilli(kidsAt).UTC()
	}
	finishSeen(&s, model.SessionStatus(status), actAt, seenAt)
	if laterAt > 0 {
		s.Later, s.LaterAt = true, time.UnixMilli(laterAt).UTC()
	}
	if gridAt > 0 {
		s.Grid, s.GridAt = true, time.UnixMilli(gridAt).UTC()
	}
	if err := d.fillWork(ctx, &s); err != nil {
		return model.Session{}, false, err
	}
	return s, true, nil
}

// finishSeen fills LastActivity / SeenAt and Unseen: something happened in
// the session after the operator last looked at it — and the turn is over.
// A session still working (active) isn't NEW yet: there's no result to
// look at until it stops (or stops running).
func finishSeen(s *model.Session, status model.SessionStatus, actAt, seenAt int64) {
	if actAt > 0 {
		s.LastActivity = time.Unix(actAt, 0).UTC()
	}
	if seenAt > 0 {
		s.SeenAt = time.Unix(seenAt, 0).UTC()
	}
	s.Unseen = actAt > seenAt && status != model.StatusActive
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// finishAttention completes the attention fields of a scanned row. A
// pending approval always means "needs you", whatever the stored column says
// (approvals live in their own table and resolve on their own).
func finishAttention(s *model.Session, attAt int64) {
	if attAt > 0 {
		s.AttentionAt = time.Unix(attAt, 0).UTC()
	}
	if s.PendingCount > 0 && s.Attention != model.AttentionNeedsYou {
		s.Attention = model.AttentionNeedsYou
		s.AttentionReason = "承認待ち"
	}
}

func finishWait(s *model.Session, waitAt int64) {
	if waitAt > 0 {
		s.WaitAt = time.UnixMilli(waitAt).UTC()
	}
}

// SetWait records what the session declared it is waiting for (set_status);
// kind "" clears it.
func (d *DB) SetWait(ctx context.Context, sessionID, kind, note string) error {
	var at any
	if kind != "" {
		at = time.Now().UnixMilli()
	} else {
		note = ""
	}
	res, err := d.sql.ExecContext(ctx, `UPDATE sessions SET wait = ?, wait_note = ?, wait_at = ?, wait_stopped = 0 WHERE session_id = ?`,
		kind, note, at, sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no session %s", sessionID)
	}
	return nil
}

// TurnWait is the wait declared during the turn a Stop just ended. A
// declaration that already went through a Stop belongs to an earlier turn
// (Claude didn't declare this time), so it is cleared and "" returned.
func (d *DB) TurnWait(ctx context.Context, sessionID string) (kind, note string, err error) {
	var stopped int
	err = d.sql.QueryRowContext(ctx, `SELECT COALESCE(wait,''), COALESCE(wait_note,''), wait_stopped FROM sessions WHERE session_id = ?`,
		sessionID).Scan(&kind, &note, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil || kind == "" {
		return "", "", err
	}
	if stopped != 0 {
		return "", "", d.SetWait(ctx, sessionID, "", "")
	}
	_, err = d.sql.ExecContext(ctx, `UPDATE sessions SET wait_stopped = 1 WHERE session_id = ?`, sessionID)
	return kind, note, err
}

// SetAttention records what a session wants from the operator.
func (d *DB) SetAttention(ctx context.Context, sessionID, kind, reason string) error {
	_, err := d.sql.ExecContext(ctx,
		`UPDATE sessions SET attention = ?, attention_reason = ?, attention_at = ? WHERE session_id = ?`,
		kind, reason, time.Now().Unix(), sessionID)
	return err
}

// ClearAttention drops the attention mark; with only != "" it clears just
// that kind (a finished tool must not erase an unread "done").
func (d *DB) ClearAttention(ctx context.Context, sessionID, only string) error {
	q := `UPDATE sessions SET attention = '', attention_reason = '' WHERE session_id = ?`
	args := []any{sessionID}
	if only != "" {
		q += ` AND attention = ?`
		args = append(args, only)
	}
	_, err := d.sql.ExecContext(ctx, q, args...)
	return err
}

// MarkSeen records that the operator looked at a session: an unread
// "done" becomes read.
func (d *DB) MarkSeen(ctx context.Context, sessionID string) error {
	if _, err := d.sql.ExecContext(ctx, `UPDATE sessions SET seen_at = MAX(?, COALESCE(last_activity,0)) WHERE session_id = ?`,
		time.Now().Unix(), sessionID); err != nil {
		return err
	}
	return d.ClearAttention(ctx, sessionID, model.AttentionDone)
}

// SetArchived flips the archived flag.
func (d *DB) SetArchived(ctx context.Context, sessionID string, archived bool) error {
	v := 0
	if archived {
		v = 1
	}
	// Putting a session away answers whatever it asked for.
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET archived = ?1, auto_archived = 0,
		attention = CASE WHEN ?1 = 1 THEN '' ELSE attention END,
		attention_reason = CASE WHEN ?1 = 1 THEN '' ELSE attention_reason END
		WHERE session_id = ?2`, v, sessionID)
	return err
}

// ColorRandom asks SetColor to draw a color that stands apart from the
// running sessions' (model.PickColor).
const ColorRandom = "random"

// SetColor stores the operator's color for a session (a "#rrggbb"), clears
// it with "" so Session.Color falls back to the automatic one, or with
// ColorRandom re-rolls it against the sessions running now.
func (d *DB) SetColor(ctx context.Context, sessionID, color string) error {
	if color == ColorRandom {
		running, err := d.runningColors(ctx)
		if err != nil {
			return err
		}
		cur := running[sessionID]
		delete(running, sessionID)
		if cur == "" {
			if s, ok, err := d.GetSession(ctx, sessionID); err == nil && ok {
				cur = s.Color()
			}
		}
		color = model.PickColor(mapValues(running), cur)
	}
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET color = NULLIF(?, '') WHERE session_id = ?`, color, sessionID)
	return err
}

// AssignRunningColors gives every running (active / idle) session that has
// no stored color one that stands apart from the other running sessions',
// oldest first, so what's on screen together never looks alike. Stored, so
// the color stays once the session stops.
func (d *DB) AssignRunningColors(ctx context.Context) error {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT session_id, COALESCE(color,'') FROM sessions
		WHERE status IN ('active','idle') AND COALESCE(archived,0) = 0
		ORDER BY first_seen`)
	if err != nil {
		return err
	}
	var used, missing []string
	for rows.Next() {
		var id, c string
		if err := rows.Scan(&id, &c); err != nil {
			rows.Close()
			return err
		}
		if c != "" {
			used = append(used, c)
		} else {
			missing = append(missing, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range missing {
		c := model.PickColor(used, "")
		if _, err := d.sql.ExecContext(ctx, `UPDATE sessions SET color = ? WHERE session_id = ? AND color IS NULL`, c, id); err != nil {
			return err
		}
		used = append(used, c)
	}
	return nil
}

// runningColors maps each running session to the color it shows.
func (d *DB) runningColors(ctx context.Context) (map[string]string, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT session_id, COALESCE(num,0), COALESCE(color,'') FROM sessions
		WHERE status IN ('active','idle') AND COALESCE(archived,0) = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var s model.Session
		if err := rows.Scan(&s.SessionID, &s.Num, &s.ColorOverride); err != nil {
			return nil, err
		}
		out[s.SessionID] = s.Color()
	}
	return out, rows.Err()
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// SetFavorite pins (or unpins) a session; the UIs call it "pin". Pinning
// stamps favorite_at, which orders pins: the most recently pinned first.
func (d *DB) SetFavorite(ctx context.Context, sessionID string, favorite bool) error {
	v := 0
	if favorite {
		v = 1
	}
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET favorite = ?,
		favorite_at = CASE WHEN ? = 1 THEN ? ELSE NULL END WHERE session_id = ?`,
		v, v, time.Now().UnixMilli(), sessionID) // ms: two quick pins still order
	return err
}

// SetLater marks a session "watch later" (or clears it). The UIs gather
// marked sessions in their own section, the most recently marked first.
func (d *DB) SetLater(ctx context.Context, sessionID string, later bool) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET later_at = CASE WHEN ? THEN ? ELSE NULL END WHERE session_id = ?`,
		later, time.Now().UnixMilli(), sessionID)
	return err
}

// SetGrid puts a session on the grid (or takes it off) — the one list the
// TUI's grid and the portal's share. Marking again keeps the first time,
// so a tile keeps its place (tiles go in grid_at order).
func (d *DB) SetGrid(ctx context.Context, sessionID string, on bool) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET grid_at = CASE WHEN ? THEN COALESCE(grid_at, ?) ELSE NULL END WHERE session_id = ?`,
		on, time.Now().UnixMilli(), sessionID)
	return err
}

// SetOrigin records who started the session ("grok" = the Grok MCP,
// ccdash handoff-mcp). The first origin sticks: a later call never moves a
// session into or out of what it was started as.
func (d *DB) SetOrigin(ctx context.Context, sessionID, origin string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET origin = ? WHERE session_id = ? AND COALESCE(origin,'') = ''`, origin, sessionID)
	return err
}

// SetBaseDir records the directory a session's work folder was made for.
func (d *DB) SetBaseDir(ctx context.Context, sessionID, base string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET base_dir = ? WHERE session_id = ? AND base_dir = ''`, base, sessionID)
	return err
}

// SetCustomTitle stores an operator-supplied title that overrides the
// transcript-derived one in the UI. Pass an empty string to clear.
func (d *DB) SetCustomTitle(ctx context.Context, sessionID, title string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET custom_title = ? WHERE session_id = ?`, title, sessionID)
	return err
}

// GetSetting returns the raw string value for a key; missing keys come back
// as ("", nil). Other errors propagate.
func (d *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := d.sql.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSetting upserts a setting value. Pass an empty string to keep the row
// but mark it explicitly empty; deletion is intentional and goes through
// DeleteSetting.
func (d *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, time.Now().UTC().Unix())
	return err
}

// AllSettings returns every row of the settings table as a key→value map.
// Missing keys are simply absent (callers treat that the same as ""). This
// is the bulk-read primitive behind settings.Load and GET /api/settings —
// one query instead of one round trip per key.
func (d *DB) AllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// SetUserGroup assigns a session to an operator-named group (rendered as
// a tab in the strip). Empty clears the assignment so the session falls
// back to its repo-based grouping.
func (d *DB) SetUserGroup(ctx context.Context, sessionID, group string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET user_group = ? WHERE session_id = ?`, group, sessionID)
	return err
}

// SetProject puts a session into an operator-named project ("" takes it
// out). A project row is created on first use with a color that stands
// apart from the other projects' (projects are drawn more prominently than
// sessions, so their colors keep apart among themselves).
func (d *DB) SetProject(ctx context.Context, sessionID, project string) error {
	if project != "" {
		if err := d.ensureProject(ctx, project); err != nil {
			return err
		}
	}
	// A project's orchestrator that leaves the project stops being one:
	// the role is about that project.
	if _, err := d.sql.ExecContext(ctx, `UPDATE sessions SET role = NULL
		WHERE session_id = ?1 AND role = ?3 AND COALESCE(project,'') <> ?2`, sessionID, project, model.RoleProjectOrchestrator); err != nil {
		return err
	}
	if _, err := d.sql.ExecContext(ctx, `UPDATE projects SET orchestrator = NULL WHERE orchestrator = ?1 AND name <> ?2`, sessionID, project); err != nil {
		return err
	}
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET project = NULLIF(?, '') WHERE session_id = ?`, project, sessionID)
	return err
}

func (d *DB) ensureProject(ctx context.Context, name string) error {
	var n int
	if err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE name = ?`, name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	used, err := d.projectColors(ctx, "")
	if err != nil {
		return err
	}
	// A new project goes to the newest end: one below the lowest ord.
	_, err = d.sql.ExecContext(ctx, `INSERT OR IGNORE INTO projects (name, color, created_at, ord)
		VALUES (?, ?, ?, (SELECT COALESCE(MIN(ord), 0) - 1 FROM projects))`,
		name, model.PickColor(used, ""), time.Now().UTC().Unix())
	return err
}

// ListProjects returns every project, the most recently created first,
// with how many working-set (non-archived) sessions each has. Projects
// whose sessions are all archived are still listed, so the picker keeps
// offering them.
func (d *DB) ListProjects(ctx context.Context) ([]model.Project, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT p.name, COALESCE(p.color,''),
		       (SELECT COUNT(*) FROM sessions s WHERE s.project = p.name AND COALESCE(s.archived,0) = 0),
		       (SELECT COUNT(*) FROM tasks t WHERE t.project = p.name AND t.archived_at IS NULL AND t.status NOT IN ('done','cancelled')),
		       COALESCE(p.dir,''), COALESCE(p.brief,''),
		       COALESCE((SELECT COALESCE(NULLIF(s.base_dir,''), s.cwd) FROM sessions s WHERE s.project = p.name AND COALESCE(s.cwd,'') <> ''
		                 ORDER BY s.last_seen DESC, s.num DESC LIMIT 1), ''),
		       COALESCE(p.orchestrator,''), COALESCE(p.orchestrator_model,''), COALESCE(p.orchestrator_effort,'')
		FROM projects p
		ORDER BY COALESCE(p.ord,0), p.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Project{}
	for rows.Next() {
		var p model.Project
		if err := rows.Scan(&p.Name, &p.Color, &p.Sessions, &p.Tasks, &p.Dir, &p.Brief, &p.RecentDir, &p.Orchestrator, &p.OrchestratorModel, &p.OrchestratorEffort); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetProjectOrder puts the named projects first, in that order, followed
// by every other project in its current order, and renumbers them all.
func (d *DB) SetProjectOrder(ctx context.Context, names []string) error {
	ps, err := d.ListProjects(ctx)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, p := range ps {
		known[p.Name] = true
	}
	var order []string
	seen := map[string]bool{}
	for _, n := range names {
		if !known[n] {
			return fmt.Errorf("no project %q", n)
		}
		if !seen[n] {
			seen[n] = true
			order = append(order, n)
		}
	}
	for _, p := range ps {
		if !seen[p.Name] {
			order = append(order, p.Name)
		}
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, n := range order {
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET ord = ? WHERE name = ?`, i, n); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MoveProject moves a project delta places in the display order (negative
// = toward the newest end of the list).
func (d *DB) MoveProject(ctx context.Context, name string, delta int) error {
	ps, err := d.ListProjects(ctx)
	if err != nil {
		return err
	}
	names := make([]string, len(ps))
	at := -1
	for i, p := range ps {
		names[i] = p.Name
		if p.Name == name {
			at = i
		}
	}
	if at < 0 {
		return fmt.Errorf("no project %q", name)
	}
	to := min(max(at+delta, 0), len(names)-1)
	if to == at {
		return nil
	}
	names = append(names[:at], names[at+1:]...)
	names = append(names[:to], append([]string{name}, names[to:]...)...)
	return d.SetProjectOrder(ctx, names)
}

// RenameProject renames a project, or merges it into to when a project of
// that name already exists (its sessions move over, from's row goes; to
// keeps its color).
func (d *DB) RenameProject(ctx context.Context, from, to string) error {
	if from == "" || to == "" {
		return fmt.Errorf("both project names are required")
	}
	if from == to {
		return nil
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE name = ?`, to).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		// to keeps its own dir and brief; what it lacks comes from from, so
		// a merge never silently drops the operator's notes.
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET
			dir = CASE WHEN COALESCE(dir,'') = '' THEN (SELECT f.dir FROM projects f WHERE f.name = ?2) ELSE dir END,
			brief = CASE WHEN COALESCE(brief,'') = '' THEN (SELECT f.brief FROM projects f WHERE f.name = ?2) ELSE brief END
			WHERE name = ?1`, to, from); err != nil {
			return err
		}
		// One orchestrator per project: to keeps its own; without one it
		// takes from's (with its model and effort), else from's steps down.
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET role = NULL
			WHERE session_id = (SELECT f.orchestrator FROM projects f WHERE f.name = ?2)
			  AND COALESCE((SELECT t.orchestrator FROM projects t WHERE t.name = ?1), '') <> ''`, to, from); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET
			orchestrator_model = CASE WHEN COALESCE(orchestrator,'') = '' THEN (SELECT f.orchestrator_model FROM projects f WHERE f.name = ?2) ELSE orchestrator_model END,
			orchestrator_effort = CASE WHEN COALESCE(orchestrator,'') = '' THEN (SELECT f.orchestrator_effort FROM projects f WHERE f.name = ?2) ELSE orchestrator_effort END,
			orchestrator = CASE WHEN COALESCE(orchestrator,'') = '' THEN (SELECT f.orchestrator FROM projects f WHERE f.name = ?2) ELSE orchestrator END
			WHERE name = ?1`, to, from); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE name = ?`, from); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE projects SET name = ? WHERE name = ?`, to, from); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET project = ? WHERE project = ?`, to, from); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET project = ? WHERE project = ?`, to, from); err != nil {
		return err
	}
	if err := bumpTasksRev(ctx, tx); err != nil {
		return err
	}
	vs, err := loadViews(ctx, tx)
	if err != nil {
		return err
	}
	if vs, changed := views.Rename(vs, from, to, n > 0, time.Now()); changed {
		if err := saveViews(ctx, tx, vs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// projectColors lists every project's color except skip's.
func (d *DB) projectColors(ctx context.Context, skip string) ([]string, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT COALESCE(color,'') FROM projects WHERE name <> ?`, skip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		if c != "" {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// SetProjectColor stores a project's color ("#rrggbb"), or with
// ColorRandom re-rolls it against the other projects' colors.
func (d *DB) SetProjectColor(ctx context.Context, project, color string) error {
	if err := d.ensureProject(ctx, project); err != nil {
		return err
	}
	if color == ColorRandom {
		used, err := d.projectColors(ctx, project)
		if err != nil {
			return err
		}
		var cur string
		_ = d.sql.QueryRowContext(ctx, `SELECT COALESCE(color,'') FROM projects WHERE name = ?`, project).Scan(&cur)
		color = model.PickColor(used, cur)
	}
	_, err := d.sql.ExecContext(ctx, `UPDATE projects SET color = ? WHERE name = ?`, color, project)
	return err
}

// AutoArchive archives sessions whose last activity is older than before:
// not running, not pinned, not in a project (both are the operator's
// "keep this" marks). Rows archived here carry auto_archived=1, so the
// upsert brings them back as soon as the session is resumed. Returns how
// many rows it archived.
func (d *DB) AutoArchive(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.sql.ExecContext(ctx, `
		UPDATE sessions SET archived = 1, auto_archived = 1
		WHERE COALESCE(archived,0) = 0 AND COALESCE(favorite,0) = 0
		  AND COALESCE(project,'') = ''
		  AND status NOT IN ('active','idle')
		  AND last_seen < ?`, before.UTC().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetTitleStatus marks title generation as running / error for the given
// sessions without touching gen_title, so the rows can show progress.
func (d *DB) SetTitleStatus(ctx context.Context, sessionIDs []string, status string) error {
	for _, id := range sessionIDs {
		if _, err := d.sql.ExecContext(ctx, `UPDATE sessions SET title_status = ? WHERE session_id = ?`, status, id); err != nil {
			return err
		}
	}
	return nil
}

// SetGenTitle stores a generated title and marks generation done.
func (d *DB) SetGenTitle(ctx context.Context, sessionID, title string) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE sessions SET gen_title = ?, gen_title_at = ?, title_status = 'done'
		WHERE session_id = ?
	`, title, time.Now().UTC().Unix(), sessionID)
	return err
}

// SweepRunningTitles flips title_status 'running' to 'error' at collector
// startup: a 'running' row at collector startup belongs to a run that died with the
// previous process.
func (d *DB) SweepRunningTitles(ctx context.Context) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET title_status = 'error' WHERE title_status = 'running'`)
	return err
}

// SetTitleIfEmpty gives a session its auto-derived title when it has none
// yet (the first prompt, from the UserPromptSubmit hook). It never replaces
// one: discovery keeps the transcript's first prompt there.
func (d *DB) SetTitleIfEmpty(ctx context.Context, sessionID, title string) error {
	if title == "" {
		return nil
	}
	_, err := d.sql.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE session_id = ? AND COALESCE(title,'') = ''`, title, sessionID)
	return err
}

func (d *DB) ListEvents(ctx context.Context, sessionID string, limit int) ([]model.Event, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, session_id, ts, event_type, COALESCE(tool,''), COALESCE(summary,''), payload
		FROM events
		WHERE session_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Event
	for rows.Next() {
		var e model.Event
		var ts int64
		var et string
		var payload string
		if err := rows.Scan(&e.ID, &e.SessionID, &ts, &et, &e.Tool, &e.Summary, &payload); err != nil {
			return nil, err
		}
		e.Timestamp = time.Unix(ts, 0).UTC()
		e.EventType = model.EventType(et)
		e.Payload = json.RawMessage(payload)
		out = append(out, e)
	}
	// reverse so caller gets ascending order
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

func (d *DB) ListPendingApprovals(ctx context.Context) ([]model.Approval, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, session_id, ts, tool, COALESCE(tool_use_id,''), tool_input, status, COALESCE(reason,'')
		FROM approvals
		WHERE status = 'pending'
		ORDER BY ts ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Approval
	for rows.Next() {
		var a model.Approval
		var ts int64
		var status, input string
		if err := rows.Scan(&a.ID, &a.SessionID, &ts, &a.Tool, &a.ToolUseID, &input, &status, &a.Reason); err != nil {
			return nil, err
		}
		a.Timestamp = time.Unix(ts, 0).UTC()
		a.Status = model.ApprovalStatus(status)
		a.ToolInput = json.RawMessage(input)
		out = append(out, a)
	}
	return out, rows.Err()
}
