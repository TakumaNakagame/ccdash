// Package fileview decides which files under a session's working directory
// the portal's file pane (and ccdash mcp's open_file) may show, and reads
// them (docs/decisions/0012-file-viewer.md).
//
// Every rule lives on the machine that holds the files: the collector
// calls this package with the session's cwd from its own DB, and a request
// can name only a path relative to it. The hub never decides anything.
//
//   - Only the cwd and what is under it, with symlinks resolved: "..", an
//     absolute path elsewhere or a link that leads out is ErrOutside. Files
//     are opened through os.Root, so a link swapped in after the check
//     still can't reach outside.
//   - Secrets are never served (Denied): .env files, keys, cloud and ssh
//     credentials, terraform state, a file that starts with a private key.
//   - Size caps: MaxText for anything shown as text, MaxImage for images.
//   - A cwd that is the home directory or / is "broad": listing it is
//     refused (it would open the whole home); a file in it can be read only
//     when the caller says so (the file open_file showed).
package fileview

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/TakumaNakagame/ccdash/internal/redact"
)

const (
	// MaxText caps a file shown as text (Markdown, code, HTML, plain).
	MaxText = 2 << 20
	// MaxImage caps an image shown inline.
	MaxImage = 10 << 20
	// MaxEntries caps one directory listing.
	MaxEntries = 2000
)

var (
	ErrOutside  = errors.New("outside the session's working directory")
	ErrDenied   = errors.New("this file is never shown (it may hold secrets)")
	ErrTooBig   = errors.New("file too large to show")
	ErrNotFound = errors.New("no such file")
	ErrNotFile  = errors.New("not a regular file")
	ErrBroad    = errors.New("the session's working directory is the home directory or /: its tree is not listed")
	ErrNoRoot   = errors.New("the session has no working directory")
)

// Kinds of file, as the portal draws them.
const (
	KindMarkdown = "md"
	KindHTML     = "html"
	KindImage    = "image"
	KindText     = "text"
	KindBinary   = "binary"
)

// Root is a session's working directory, resolved.
type Root struct {
	dir   string // real path (symlinks resolved)
	Broad bool   // the home directory or /
}

// Open resolves cwd. It must be an existing absolute directory.
func Open(cwd string) (Root, error) {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return Root{}, ErrNoRoot
	}
	real, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return Root{}, ErrNoRoot
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return Root{}, ErrNoRoot
	}
	r := Root{dir: real}
	if real == "/" {
		r.Broad = true
	} else if home, err := os.UserHomeDir(); err == nil {
		if h, err := filepath.EvalSymlinks(home); err == nil && h == real {
			r.Broad = true
		}
	}
	return r, nil
}

// System is the whole file system as a (broad) root, for one file outside
// the working directory that the caller has already established the session
// wrote itself (internal/sessfiles). Denied sees the full path.
func System() Root { return Root{dir: "/", Broad: true} }

// Look says whether rel is there and may be shown — inside the root, not
// denied, a regular file or a directory — without opening it.
func (r Root) Look(rel string) (dir bool, st fs.FileInfo, err error) {
	rel, err = r.Rel(rel)
	if err != nil {
		return false, nil, err
	}
	if Denied(rel) != "" {
		return false, nil, ErrDenied
	}
	real, err := r.resolve(rel)
	if err != nil {
		return false, nil, err
	}
	if Denied(real) != "" {
		return false, nil, ErrDenied
	}
	st, err = os.Stat(filepath.Join(r.dir, filepath.FromSlash(real)))
	if err != nil {
		return false, nil, ErrNotFound
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		return false, nil, ErrNotFile
	}
	return st.IsDir(), st, nil
}

// Dir is the resolved working directory.
func (r Root) Dir() string { return r.dir }

// Rel turns p (relative to the root, or absolute under it) into a clean
// slash-separated path relative to the root ("" = the root itself), with
// nothing resolved yet. It refuses anything that leaves the root lexically.
func (r Root) Rel(p string) (string, error) {
	p = strings.TrimSpace(p)
	if strings.ContainsRune(p, 0) {
		return "", ErrOutside
	}
	if filepath.IsAbs(p) {
		// An absolute path names the same file through the cwd as given
		// or through its resolved form.
		rel, ok := under(r.dir, filepath.Clean(p))
		if !ok {
			if real, err := filepath.EvalSymlinks(p); err == nil {
				rel, ok = under(r.dir, real)
			}
		}
		if !ok {
			return "", ErrOutside
		}
		p = rel
	}
	c := path.Clean("/" + filepath.ToSlash(p))[1:]
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", ErrOutside
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if part == ".." {
			return "", ErrOutside
		}
	}
	return c, nil
}

func under(root, abs string) (string, bool) {
	if abs == root {
		return "", true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	if !strings.HasPrefix(abs, prefix) {
		return "", false
	}
	return filepath.ToSlash(strings.TrimPrefix(abs, prefix)), true
}

// resolve follows rel's symlinks and returns the real path relative to the
// root; ErrOutside when it lands outside, ErrNotFound when it isn't there.
func (r Root) resolve(rel string) (string, error) {
	real, err := filepath.EvalSymlinks(filepath.Join(r.dir, filepath.FromSlash(rel)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ErrNotFound
		}
		return "", ErrOutside
	}
	out, ok := under(r.dir, real)
	if !ok {
		return "", ErrOutside
	}
	return out, nil
}

// Entry is one row of a directory listing.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"` // relative to the root
	Dir     bool      `json:"dir,omitempty"`
	Link    bool      `json:"link,omitempty"`
	Size    int64     `json:"size,omitempty"`
	ModTime time.Time `json:"mtime,omitzero"`
	// Denied says why the entry can't be opened ("" = it can).
	Denied string `json:"denied,omitempty"`
}

// List reads one directory (rel to the root): folders first, then files,
// each by name, at most MaxEntries.
func (r Root) List(dir string) ([]Entry, bool, error) {
	if r.Broad {
		return nil, false, ErrBroad
	}
	rel, err := r.Rel(dir)
	if err != nil {
		return nil, false, err
	}
	if why := Denied(rel); why != "" && rel != "" {
		return nil, false, ErrDenied
	}
	real, err := r.resolve(rel)
	if err != nil {
		return nil, false, err
	}
	if why := Denied(real); why != "" && real != "" {
		return nil, false, ErrDenied
	}
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return nil, false, ErrNoRoot
	}
	defer root.Close()
	name := real
	if name == "" {
		name = "."
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, false, ErrNotFound
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, false, ErrNotFile
	}
	out := make([]Entry, 0, len(ents))
	for _, e := range ents {
		p := path.Join(rel, e.Name())
		row := Entry{Name: e.Name(), Path: p}
		info, _ := e.Info()
		if e.Type()&fs.ModeSymlink != 0 {
			row.Link = true
			to, err := r.resolve(p)
			switch {
			case err != nil:
				row.Denied = ErrOutside.Error()
			default:
				if st, err := root.Stat(orDot(to)); err == nil {
					info = st
				}
				if why := Denied(to); why != "" {
					row.Denied = why
				}
			}
		}
		if info != nil {
			row.Dir = info.IsDir()
			row.ModTime = info.ModTime().UTC()
			if !row.Dir {
				row.Size = info.Size()
			}
		}
		if row.Denied == "" {
			row.Denied = Denied(p)
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	more := false
	if len(out) > MaxEntries {
		out, more = out[:MaxEntries], true
	}
	return out, more, nil
}

func orDot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

// File is a file to show.
type File struct {
	Path    string    `json:"path"` // relative to the root, as asked
	Kind    string    `json:"kind"`
	Media   string    `json:"media"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
	Data    []byte    `json:"-"`
}

// Stat checks p the way Read does — inside the root, not denied, a regular
// file under its cap, no private key — without keeping its bytes.
func (r Root) Stat(p string, allowBroad bool) (File, error) {
	f, err := r.read(p, allowBroad, false)
	f.Data = nil
	return f, err
}

// Read returns p's bytes (text: secrets masked by redact) with its kind.
// allowBroad lets a broad root (home, /) serve this one file — the caller
// has checked it is the file open_file showed.
func (r Root) Read(p string, allowBroad bool) (File, error) {
	return r.read(p, allowBroad, true)
}

func (r Root) read(p string, allowBroad, keep bool) (File, error) {
	if r.Broad && !allowBroad {
		return File{}, ErrBroad
	}
	rel, err := r.Rel(p)
	if err != nil {
		return File{}, err
	}
	if rel == "" {
		return File{}, ErrNotFile
	}
	if Denied(rel) != "" {
		return File{}, ErrDenied
	}
	real, err := r.resolve(rel)
	if err != nil {
		return File{}, err
	}
	if Denied(real) != "" {
		return File{}, ErrDenied
	}
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return File{}, ErrNoRoot
	}
	defer root.Close()
	fh, err := root.Open(real)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return File{}, ErrNotFound
		}
		return File{}, ErrOutside
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return File{}, ErrNotFile
	}
	// The file opened must be the one checked (a link swapped in between
	// can't point outside — os.Root — but could point at a denied file).
	if again, err := os.Stat(filepath.Join(r.dir, filepath.FromSlash(real))); err != nil || !os.SameFile(st, again) {
		return File{}, ErrNotFound
	}
	out := File{Path: rel, Size: st.Size(), ModTime: st.ModTime().UTC()}
	out.Kind, out.Media = kindOf(rel)
	head := make([]byte, 8<<10)
	n, _ := io.ReadFull(fh, head)
	head = head[:n]
	if out.Kind == KindBinary && looksText(head) {
		out.Kind, out.Media = KindText, "text/plain; charset=utf-8"
	}
	limit := int64(MaxText)
	if out.Kind == KindImage || out.Kind == KindBinary {
		limit = MaxImage
	}
	if privateKey(head) {
		return File{}, ErrDenied
	}
	if out.Size > limit {
		return out, fmt.Errorf("%w (%d bytes; the limit is %d)", ErrTooBig, out.Size, limit)
	}
	if !keep {
		return out, nil
	}
	rest, err := io.ReadAll(io.LimitReader(fh, limit+1-int64(n)))
	if err != nil {
		return File{}, ErrNotFound
	}
	data := append(head, rest...)
	if int64(len(data)) > limit {
		return out, ErrTooBig
	}
	if privateKey(data) {
		return File{}, ErrDenied
	}
	if out.Kind != KindImage && out.Kind != KindBinary {
		data = []byte(redact.String(string(data)))
	}
	out.Data = data
	return out, nil
}

var textExt = map[string]bool{
	".txt": true, ".log": true, ".csv": true, ".tsv": true, ".json": true, ".jsonl": true, ".yaml": true, ".yml": true,
	".toml": true, ".ini": true, ".cfg": true, ".conf": true, ".xml": true, ".svg": true, ".go": true, ".mod": true, ".sum": true,
	".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true, ".css": true, ".scss": true,
	".py": true, ".rb": true, ".rs": true, ".java": true, ".kt": true, ".swift": true, ".c": true, ".h": true, ".cc": true,
	".cpp": true, ".hpp": true, ".cs": true, ".php": true, ".sh": true, ".bash": true, ".zsh": true, ".fish": true,
	".sql": true, ".tf": true, ".hcl": true, ".lua": true, ".vim": true, ".el": true, ".proto": true, ".graphql": true,
	".dockerfile": true, ".gitignore": true, ".editorconfig": true, ".diff": true, ".patch": true, ".rst": true, ".adoc": true,
}

var imageMedia = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
}

func kindOf(rel string) (kind, media string) {
	ext := strings.ToLower(path.Ext(rel))
	switch {
	case ext == ".md" || ext == ".markdown":
		return KindMarkdown, "text/markdown; charset=utf-8"
	case ext == ".html" || ext == ".htm":
		return KindHTML, "text/html; charset=utf-8"
	case imageMedia[ext] != "":
		return KindImage, imageMedia[ext]
	case textExt[ext]:
		// SVG is shown as text: as an image on the hub's origin it could
		// run script.
		return KindText, "text/plain; charset=utf-8"
	}
	base := strings.ToLower(path.Base(rel))
	switch base {
	case "makefile", "dockerfile", "readme", "license", "go.mod", "go.sum", "procfile", "gemfile", "rakefile":
		return KindText, "text/plain; charset=utf-8"
	}
	m := mime.TypeByExtension(ext)
	if m == "" {
		m = "application/octet-stream"
	}
	return KindBinary, m
}

func looksText(b []byte) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	// Cut a partial rune at the end of the sample.
	for i := 0; i < 3 && len(b) > 0 && !utf8.Valid(b); i++ {
		b = b[:len(b)-1]
	}
	return utf8.Valid(b)
}

// privateKey reports a PEM private key: its BEGIN line followed by a line
// of base64 (a document that only names the header, or shows "...",
// stays readable).
func privateKey(b []byte) bool {
	if !bytes.Contains(b, []byte("PRIVATE KEY-----")) {
		return false
	}
	lines := bytes.Split(b, []byte("\n"))
	for i, l := range lines {
		l = bytes.TrimSpace(l)
		if !bytes.HasPrefix(l, []byte("-----BEGIN ")) || !bytes.HasSuffix(l, []byte("PRIVATE KEY-----")) {
			continue
		}
		if i+1 >= len(lines) {
			return true // cut at the sample's end: count it
		}
		next := bytes.TrimSpace(lines[i+1])
		if bytes.HasPrefix(next, []byte("Proc-Type:")) || base64Line(next) {
			return true
		}
	}
	return false
}

func base64Line(l []byte) bool {
	if len(l) < 32 {
		return false
	}
	for _, c := range l {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}
