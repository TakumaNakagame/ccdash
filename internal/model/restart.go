package model

import "time"

// RestartState is a collector's scheduled restart (GET /api/restart): a
// restart asked for "when idle" waits until no hosted claude is busy, then
// restarts the collector and resumes every hosted session. The TUI, the
// portal, the Android app and MCP all draw their warning from it; the hub
// carries it per device (/api/devices → restart).
type RestartState struct {
	Pending  bool      `json:"pending"`
	Since    time.Time `json:"since,omitzero"`
	Deadline time.Time `json:"deadline,omitzero"`
	// By says where it was asked from ("portal", "tui", "cli", "mcp").
	By string `json:"by,omitempty"`
	// Waiting lists the hosted sessions the restart waits for.
	Waiting []RestartBlocker `json:"waiting"`
	// Hosted is how many sessions the restart stops and resumes;
	// Unregistered the hosted claudes with no session yet, which it drops.
	Hosted       int `json:"hosted"`
	Unregistered int `json:"unregistered,omitempty"`
	// Last / LastAt: how the previous scheduled restart ended without
	// running ("cancelled", "expired"), kept for a while for the UIs.
	Last       string    `json:"last,omitempty"`
	LastAt     time.Time `json:"last_at,omitzero"`
	CanRestart bool      `json:"can_restart"`
	// Busy lists, scheduled or not, what a restart right now would cut off
	// (Kind work) or take the open question away from (Kind ask). Always
	// there, [] for none: a collector without it doesn't tell the sessions
	// it cut off to go on, and clients word their warning by that.
	Busy []RestartBlocker `json:"busy"`
	// Archived is how many hosted sessions end without being resumed:
	// archived ones nobody is waiting for.
	Archived int `json:"archived,omitempty"`
	// Result is what the last restart did to the sessions.
	Result *RestartResult `json:"result,omitempty"`
}

// RestartResult reports a finished restart: how many sessions came back,
// which were told to go on, which lost the dialog they were showing, and
// which did not come back (Why says what happened).
type RestartResult struct {
	At        time.Time        `json:"at"`
	Done      bool             `json:"done"` // false while sessions are still being resumed
	Resumed   int              `json:"resumed"`
	Continued []RestartBlocker `json:"continued,omitempty"`
	Asked     []RestartBlocker `json:"asked,omitempty"`
	Failed    []RestartBlocker `json:"failed,omitempty"`
}

// RestartBlocker.Kind: mid-work, or holding a question for the operator.
const (
	RestartKindWork = "work"
	RestartKindAsk  = "ask"
)

// RestartNudge is the first prompt of a session whose work a restart cut
// off (internal/server/restart.go), given once, with its --resume. It asks
// to look before going on — the last command may or may not have run — and
// gives no permission.
const RestartNudge = "[ccdash] ccdash の再起動で、作業が途中で中断されました。直前の操作が済んでいるかどうかは分かりません。" +
	"まず、ファイルや git、実行していたコマンドの結果など、今の状態を確かめてください。済んでいる操作は繰り返さず、残りを続けてください。" +
	"確認が必要な操作は、これまでどおり確認を取ってください。"

// Attention reasons a restart leaves: the dialog a session was showing is
// gone after --resume; a session did not come back.
const (
	RestartAskReason    = "再起動で確認の画面が消えました"
	RestartFailedReason = "再起動の後に再開できませんでした"
)

// RestartBlocker is one hosted session a scheduled restart waits for.
type RestartBlocker struct {
	SessionID string `json:"session_id"`
	Num       int64  `json:"num,omitempty"`
	Title     string `json:"title,omitempty"`
	// Why: 作業中 / 承認待ち / 質問: … / 確認: … / バックグラウンド待ち: …
	Why string `json:"why"`
	// Kind is RestartKindWork or RestartKindAsk.
	Kind string `json:"kind,omitempty"`
}

// RestartWhenIdle / RestartNow are the "when" of POST /api/restart.
const (
	RestartWhenIdle = "idle"
	RestartNow      = "now"
)
