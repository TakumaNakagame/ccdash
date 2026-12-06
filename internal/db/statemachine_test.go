package db

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// TestStateMachine runs random sequences of the operations the collector,
// the clients and MCP perform on sessions, and checks the database's
// invariants after every step. A failure prints the seed and the steps,
// so it can be replayed: a counterexample to an invariant nobody wrote
// down before.
//
// Invariants (each documented in CLAUDE.md or the code that keeps it):
//   - num is unique and a session keeps its num forever;
//   - at most one project-orchestrator per project, and a project's
//     orchestrator pointer names a row that is one, in that project;
//   - AutoArchive never archives a pinned row, a project member, or an
//     active / idle session;
//   - an active session is never unseen; right after MarkSeen it isn't;
//   - pinned ⇔ PinnedAt set;
//   - a manual archive is never undone by the session coming back;
//   - SetTitleIfEmpty never replaces a title;
//   - after RenameProject(from, to) nothing is left under `from`.
func TestStateMachine(t *testing.T) {
	steps := 60
	if testing.Short() {
		steps = 25
	}
	f := func(seed int64) bool {
		if err := runMachine(t, seed, steps); err != nil {
			t.Logf("seed %d: %v", seed, err)
			return false
		}
		return true
	}
	cfg := &quick.Config{MaxCount: 40}
	if n := stateMachineRuns(); n > 0 {
		cfg.MaxCount = n
	}
	if testing.Short() {
		cfg.MaxCount = 10
	}
	if err := quick.Check(f, cfg); err != nil {
		t.Fatal(err)
	}
}

type machine struct {
	d       *DB
	ctx     context.Context
	rnd     *rand.Rand
	log     []string
	nums    map[string]int64 // first num seen per session
	manual  map[string]bool  // archived by hand (SetArchived true)
	titles  map[string]string
	ids     []string
	projs   []string
	clockAt time.Time
}

func runMachine(t *testing.T, seed int64, steps int) (err error) {
	d, oerr := Open(filepath.Join(t.TempDir(), fmt.Sprintf("sm-%d.sqlite", seed)))
	if oerr != nil {
		return oerr
	}
	defer d.Close()
	m := &machine{
		d: d, ctx: context.Background(), rnd: rand.New(rand.NewSource(seed)),
		nums: map[string]int64{}, manual: map[string]bool{}, titles: map[string]string{},
		ids:     []string{"s-a", "s-b", "s-c", "s-d", "s-e", "s-f"},
		projs:   []string{"alpha", "beta", "gamma"},
		clockAt: time.Now().Add(-48 * time.Hour),
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w\nsteps:\n  %s", err, strings.Join(m.log, "\n  "))
		}
	}()
	for i := 0; i < steps; i++ {
		if err := m.step(); err != nil {
			return err
		}
		if err := m.check(); err != nil {
			return err
		}
	}
	return nil
}

func (m *machine) id() string   { return m.ids[m.rnd.Intn(len(m.ids))] }
func (m *machine) proj() string { return m.projs[m.rnd.Intn(len(m.projs))] }

func (m *machine) exists(id string) bool {
	_, ok, _ := m.d.GetSession(m.ctx, id)
	return ok
}

var statuses = []model.SessionStatus{model.StatusActive, model.StatusIdle, model.StatusStopped}

func (m *machine) step() error {
	id := m.id()
	switch op := m.rnd.Intn(13); op {
	case 0, 1, 2: // a hook / discovery touches the session
		st := statuses[m.rnd.Intn(len(statuses))]
		m.clockAt = m.clockAt.Add(time.Duration(m.rnd.Intn(3600)) * time.Second)
		s := &model.Session{SessionID: id, Cwd: "/w/" + id, Status: st, LastSeen: m.clockAt, LastActivity: m.clockAt}
		if m.rnd.Intn(3) == 0 {
			s.Title = "discovered " + id
		}
		m.log = append(m.log, fmt.Sprintf("upsert %s %s", id, st))
		if err := m.d.UpsertSession(m.ctx, s); err != nil {
			return err
		}
		if s.Title != "" {
			m.titles[id] = s.Title
		}
	case 3:
		if !m.exists(id) {
			return nil
		}
		v := m.rnd.Intn(2) == 0
		m.log = append(m.log, fmt.Sprintf("pin %s %v", id, v))
		return m.d.SetFavorite(m.ctx, id, v)
	case 4:
		if !m.exists(id) {
			return nil
		}
		p := m.proj()
		if m.rnd.Intn(4) == 0 {
			p = ""
		}
		m.log = append(m.log, fmt.Sprintf("project %s %q", id, p))
		return m.d.SetProject(m.ctx, id, p)
	case 5:
		from, to := m.proj(), m.proj()
		if from == to {
			return nil
		}
		m.log = append(m.log, fmt.Sprintf("rename %s → %s", from, to))
		if err := m.d.RenameProject(m.ctx, from, to); err != nil {
			return nil // renaming a project that doesn't exist is refused: fine
		}
		var n int
		if err := m.d.sql.QueryRowContext(m.ctx, `SELECT COUNT(*) FROM sessions WHERE project = ?`, from).Scan(&n); err != nil {
			return err
		}
		var p int
		if err := m.d.sql.QueryRowContext(m.ctx, `SELECT COUNT(*) FROM projects WHERE name = ?`, from).Scan(&p); err != nil {
			return err
		}
		if n != 0 || p != 0 {
			return fmt.Errorf("after rename %s → %s: %d sessions and %d projects still under %q", from, to, n, p, from)
		}
	case 6:
		if !m.exists(id) {
			return nil
		}
		v := m.rnd.Intn(2) == 0
		m.log = append(m.log, fmt.Sprintf("archive %s %v", id, v))
		if err := m.d.SetArchived(m.ctx, id, v); err != nil {
			return err
		}
		m.manual[id] = v
	case 7:
		before := m.clockAt.Add(time.Duration(m.rnd.Intn(48)) * time.Hour)
		m.log = append(m.log, fmt.Sprintf("autoarchive before %s", before.Format(time.RFC3339)))
		prev, err := m.archivedSet()
		if err != nil {
			return err
		}
		if _, err := m.d.AutoArchive(m.ctx, before); err != nil {
			return err
		}
		rows, err := m.d.ListSessions(m.ctx, true)
		if err != nil {
			return err
		}
		for _, s := range rows {
			if prev[s.SessionID] {
				continue
			}
			if s.Favorite || s.Project != "" || s.Status == model.StatusActive || s.Status == model.StatusIdle {
				return fmt.Errorf("AutoArchive archived %s (pinned=%v project=%q status=%s)", s.SessionID, s.Favorite, s.Project, s.Status)
			}
		}
	case 8:
		if !m.exists(id) {
			return nil
		}
		m.log = append(m.log, "seen "+id)
		if err := m.d.MarkSeen(m.ctx, id); err != nil {
			return err
		}
		s, _, err := m.d.GetSession(m.ctx, id)
		if err != nil {
			return err
		}
		if s.Unseen {
			return fmt.Errorf("%s unseen right after MarkSeen", id)
		}
	case 9:
		if !m.exists(id) {
			return nil
		}
		role := []string{"", model.RoleOrchestrator, model.RoleProjectOrchestrator}[m.rnd.Intn(3)]
		m.log = append(m.log, fmt.Sprintf("role %s %q", id, role))
		_, _ = m.d.SetRole(m.ctx, id, role, "") // a refusal (no project) is fine
	case 10:
		if !m.exists(id) {
			return nil
		}
		parent := m.id()
		m.log = append(m.log, fmt.Sprintf("parent %s ← %s", id, parent))
		_ = m.d.SetParent(m.ctx, id, parent, "")
	case 11:
		if !m.exists(id) {
			return nil
		}
		t := fmt.Sprintf("prompt %d", m.rnd.Intn(100))
		m.log = append(m.log, fmt.Sprintf("title-if-empty %s %q", id, t))
		if err := m.d.SetTitleIfEmpty(m.ctx, id, t); err != nil {
			return err
		}
		if m.titles[id] == "" {
			s, _, _ := m.d.GetSession(m.ctx, id)
			m.titles[id] = s.Title
		}
	case 12:
		if !m.exists(id) {
			return nil
		}
		v := m.rnd.Intn(2) == 0
		m.log = append(m.log, fmt.Sprintf("later %s %v", id, v))
		return m.d.SetLater(m.ctx, id, v)
	}
	return nil
}

func (m *machine) archivedSet() (map[string]bool, error) {
	rows, err := m.d.ListSessions(m.ctx, true)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range rows {
		out[s.SessionID] = true
	}
	return out, nil
}

// check runs the invariants that hold after every step.
func (m *machine) check() error {
	live, err := m.d.ListSessions(m.ctx, false)
	if err != nil {
		return err
	}
	arch, err := m.d.ListSessions(m.ctx, true)
	if err != nil {
		return err
	}
	seenNum := map[int64]string{}
	orchOf := map[string][]string{}
	for _, s := range append(live, arch...) {
		if s.Num == 0 {
			return fmt.Errorf("%s has no num", s.SessionID)
		}
		if other, dup := seenNum[s.Num]; dup && other != s.SessionID {
			return fmt.Errorf("num %d on %s and %s", s.Num, other, s.SessionID)
		}
		seenNum[s.Num] = s.SessionID
		if first, ok := m.nums[s.SessionID]; ok && first != s.Num {
			return fmt.Errorf("%s renumbered %d → %d", s.SessionID, first, s.Num)
		}
		m.nums[s.SessionID] = s.Num
		if s.Status == model.StatusActive && s.Unseen {
			return fmt.Errorf("%s is active and unseen", s.SessionID)
		}
		if s.Favorite != !s.PinnedAt.IsZero() {
			return fmt.Errorf("%s pinned=%v but PinnedAt=%v", s.SessionID, s.Favorite, s.PinnedAt)
		}
		if s.Role == model.RoleProjectOrchestrator {
			if s.Project == "" {
				return fmt.Errorf("%s is a project orchestrator outside any project", s.SessionID)
			}
			orchOf[s.Project] = append(orchOf[s.Project], s.SessionID)
		}
		if want := m.titles[s.SessionID]; want != "" && s.Title != want && !strings.HasPrefix(s.Title, "discovered ") {
			return fmt.Errorf("%s title %q, want %q (SetTitleIfEmpty replaced it?)", s.SessionID, s.Title, want)
		}
		m.titles[s.SessionID] = s.Title
	}
	for p, ids := range orchOf {
		if len(ids) > 1 {
			return fmt.Errorf("project %s has %d orchestrators: %v", p, len(ids), ids)
		}
	}
	rows, err := m.d.sql.QueryContext(m.ctx, `SELECT name, COALESCE(orchestrator,'') FROM projects`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, orch string
		if err := rows.Scan(&name, &orch); err != nil {
			return err
		}
		if orch == "" {
			continue
		}
		s, ok, err := m.d.GetSession(m.ctx, orch)
		if err != nil {
			return err
		}
		if !ok || s.Role != model.RoleProjectOrchestrator || s.Project != name {
			return fmt.Errorf("project %s points at orchestrator %s, which is role=%q project=%q (exists=%v)", name, orch, s.Role, s.Project, ok)
		}
	}
	// A manual archive is never undone by the session coming back.
	archived := map[string]bool{}
	for _, s := range arch {
		archived[s.SessionID] = true
	}
	for id, v := range m.manual {
		if v && !archived[id] {
			return fmt.Errorf("%s was archived by hand and came back by itself", id)
		}
	}
	return rows.Err()
}

// stateMachineRuns: CCDASH_SM_RUNS=<n> searches longer (e.g. 1000) than
// the default CI run.
func stateMachineRuns() int {
	var n int
	fmt.Sscan(os.Getenv("CCDASH_SM_RUNS"), &n)
	return n
}
