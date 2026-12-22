package selfupdate

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func resetToken() { token, tokenAt = "", time.Time{} }

func TestAPITokenPrecedence(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no gh on PATH
	t.Setenv("CCDASH_GITHUB_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	resetToken()
	if got := apiToken(); got != "" {
		t.Fatalf("no sources: token = %q", got)
	}

	t.Setenv("GH_TOKEN", "gh")
	t.Setenv("GITHUB_TOKEN", "github")
	resetToken()
	if got := apiToken(); got != "github" {
		t.Fatalf("GITHUB_TOKEN should beat GH_TOKEN, got %q", got)
	}
	t.Setenv("CCDASH_GITHUB_TOKEN", "ccdash")
	resetToken()
	if got := apiToken(); got != "ccdash" {
		t.Fatalf("CCDASH_GITHUB_TOKEN should win, got %q", got)
	}

	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/x", nil)
	setAPIHeaders(req)
	if req.Header.Get("Authorization") != "Bearer ccdash" {
		t.Fatalf("Authorization = %q", req.Header.Get("Authorization"))
	}
	resetToken()
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestExpiredToken: a long-running collector whose token expired takes a
// new one, and with none to be had asks anonymously.
func TestExpiredToken(t *testing.T) {
	for _, k := range []string{"CCDASH_GITHUB_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"} {
		t.Setenv(k, "")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gh := func(tok string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho "+tok+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defer resetToken()
	var sent []string
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		a := r.Header.Get("Authorization")
		sent = append(sent, a)
		code := http.StatusOK
		if a != "" && a != "Bearer good" {
			code = http.StatusUnauthorized
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	ask := func(want ...string) {
		t.Helper()
		sent = nil
		resp, err := apiDo(context.Background(), c, "https://api.github.com/x")
		if err != nil || resp.StatusCode != http.StatusOK || !reflect.DeepEqual(sent, want) {
			t.Errorf("%v %v, sent %q, want %q", resp.StatusCode, err, sent, want)
		}
	}
	gh("old")
	resetToken()
	if apiToken() != "old" {
		t.Fatal("no token from gh")
	}
	gh("good")
	ask("Bearer old", "Bearer good")
	gh("bad")
	resetToken()
	ask("Bearer bad", "")
	ask("")
}
