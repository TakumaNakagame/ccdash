package fileview

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture: <tmp>/work is the root; <tmp>/outside.md sits next to it.
func fixture(t *testing.T) (Root, string) {
	t.Helper()
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	write(t, filepath.Join(work, "reports", "draft.md"), "# 下書き\n\n本文\n")
	write(t, filepath.Join(work, "main.go"), "package main\n")
	write(t, filepath.Join(work, ".env"), "TOKEN=x\n")
	write(t, filepath.Join(work, ".env.example"), "TOKEN=\n")
	write(t, filepath.Join(work, "deploy.pem"), "x\n")
	write(t, filepath.Join(work, ".git", "config"), "[core]\n")
	write(t, filepath.Join(work, "sub", ".aws", "credentials"), "[default]\n")
	// A fake PEM block, put together here so secret scanners don't flag the source.
	pemHead := "-----BEGIN " + "OPENSSH PRIVATE" + " KEY-----"
	write(t, filepath.Join(work, "key.txt"), pemHead+"\n"+strings.Repeat("QUFB", 16)+"\n-----END OPENSSH PRIVATE"+" KEY-----\n")
	write(t, filepath.Join(work, "about-keys.md"), "Keys start with `-----BEGIN PRIVATE KEY-----` and then...\n")
	write(t, filepath.Join(work, "secret-token.md"), "token: ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n")
	write(t, filepath.Join(tmp, "outside.md"), "outside\n")
	if err := os.Symlink(filepath.Join(tmp, "outside.md"), filepath.Join(work, "out-link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(work, ".env"), filepath.Join(work, "env-link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("reports/draft.md", filepath.Join(work, "in-link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmp, filepath.Join(work, "up")); err != nil {
		t.Fatal(err)
	}
	r, err := Open(work)
	if err != nil {
		t.Fatal(err)
	}
	return r, tmp
}

func TestReadConfined(t *testing.T) {
	r, tmp := fixture(t)
	cases := []struct {
		path string
		want error
	}{
		{"reports/draft.md", nil},
		{"./reports/../reports/draft.md", ErrOutside}, // any ".." is refused
		{"./reports/draft.md", nil},
		{filepath.Join(r.Dir(), "main.go"), nil},
		{"in-link.md", nil},
		{".env.example", nil},
		{"about-keys.md", nil},
		{"../outside.md", ErrOutside},
		{"reports/../../outside.md", ErrOutside},
		{filepath.Join(tmp, "outside.md"), ErrOutside},
		{"/etc/passwd", ErrOutside},
		{"out-link.md", ErrOutside},
		{"up/outside.md", ErrOutside},
		{".env", ErrDenied},
		{"env-link.md", ErrDenied},
		{"deploy.pem", ErrDenied},
		{".git/config", ErrDenied},
		{"sub/.aws/credentials", ErrDenied},
		{"key.txt", ErrDenied},
		{"nope.md", ErrNotFound},
		{"reports", ErrNotFile},
		{"", ErrNotFile},
	}
	for _, c := range cases {
		_, err := r.Read(c.path, false)
		if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("Read(%q) = %v, want %v", c.path, err, c.want)
		}
	}
}

func TestReadKindsAndRedact(t *testing.T) {
	r, _ := fixture(t)
	f, err := r.Read("reports/draft.md", false)
	if err != nil || f.Kind != KindMarkdown || f.Path != "reports/draft.md" || !strings.Contains(string(f.Data), "下書き") {
		t.Fatalf("md: %+v %v", f, err)
	}
	f, err = r.Read("main.go", false)
	if err != nil || f.Kind != KindText {
		t.Fatalf("go: %+v %v", f, err)
	}
	f, err = r.Read("secret-token.md", false)
	if err != nil || strings.Contains(string(f.Data), "ghp_aaaa") {
		t.Fatalf("token not masked: %q %v", f.Data, err)
	}
}

func TestSizeCap(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "big.md"), strings.Repeat("a", MaxText+1))
	r, _ := Open(dir)
	if _, err := r.Read("big.md", false); !errors.Is(err, ErrTooBig) {
		t.Fatalf("big: %v", err)
	}
	if f, err := r.Stat("big.md", false); !errors.Is(err, ErrTooBig) || f.Size != MaxText+1 {
		t.Fatalf("stat big: %+v %v", f, err)
	}
}

func TestList(t *testing.T) {
	r, _ := fixture(t)
	ents, _, err := r.List("")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Entry{}
	for _, e := range ents {
		got[e.Name] = e
	}
	if !got["reports"].Dir || got["reports"].Denied != "" {
		t.Errorf("reports: %+v", got["reports"])
	}
	for _, n := range []string{".env", ".git", "deploy.pem", "out-link.md", "env-link.md", "up"} {
		if got[n].Denied == "" {
			t.Errorf("%s should be denied: %+v", n, got[n])
		}
	}
	if got["in-link.md"].Denied != "" || got["in-link.md"].Dir {
		t.Errorf("in-link: %+v", got["in-link.md"])
	}
	if ents[0].Name != "reports" && ents[0].Name != "sub" && !ents[0].Dir {
		t.Errorf("folders first: %+v", ents[0])
	}
	if _, _, err := r.List("../"); !errors.Is(err, ErrOutside) {
		t.Errorf("list ..: %v", err)
	}
	if _, _, err := r.List("up"); !errors.Is(err, ErrOutside) {
		t.Errorf("list up: %v", err)
	}
	if _, _, err := r.List(".git"); !errors.Is(err, ErrDenied) {
		t.Errorf("list .git: %v", err)
	}
}

func TestBroadRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, "notes.md"), "x\n")
	r, err := Open(home)
	if err != nil || !r.Broad {
		t.Fatalf("home should be broad: %+v %v", r, err)
	}
	if _, _, err := r.List(""); !errors.Is(err, ErrBroad) {
		t.Errorf("list home: %v", err)
	}
	if _, err := r.Read("notes.md", false); !errors.Is(err, ErrBroad) {
		t.Errorf("read home: %v", err)
	}
	if _, err := r.Read("notes.md", true); err != nil {
		t.Errorf("read allowed file: %v", err)
	}
}

func TestDenied(t *testing.T) {
	deny := []string{".env", "app/.env.local", "prod.env", ".npmrc", "id_ed25519", "id_rsa.pub", "x/credentials.json",
		"secrets.yaml", "a/b/terraform.tfstate.backup", "prod.tfvars", "cfg/kubeconfig", ".claude/settings.local.json",
		".claude-ent/x", ".config/gcloud/creds.db", ".ssh/config", "certs/server.key", "vault.kdbx"}
	allow := []string{"README.md", ".env.example", "reports/a.md", ".claude/settings.json", ".claude/skills/x/SKILL.md",
		"docs/environment.md", "keyboard.go", "src/secretsmanager.go", "envoy.yaml"}
	for _, p := range deny {
		if Denied(p) == "" {
			t.Errorf("%s should be denied", p)
		}
	}
	for _, p := range allow {
		if why := Denied(p); why != "" {
			t.Errorf("%s should be allowed (%s)", p, why)
		}
	}
}
