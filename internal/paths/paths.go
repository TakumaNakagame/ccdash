package paths

import (
	"os"
	"path/filepath"
	"strconv"
)

// DefaultHost is the loopback address every collector listens on for hooks.
const DefaultHost = "127.0.0.1"

// DefaultPort is the collector's port: 9123, or $CCDASH_PORT when that is a
// valid port. The variable exists for the end-to-end tests (internal/e2e),
// which run a whole stack — collector, hooks, ccdash mcp — next to the real
// one; everything that dials or installs the collector's address reads it.
var DefaultPort = portFromEnv(os.Getenv("CCDASH_PORT"), 9123)

func portFromEnv(v string, def int) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return def
	}
	return n
}

func StateDir() (string, error) {
	xdg := os.Getenv("XDG_STATE_HOME")
	if xdg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		xdg = filepath.Join(home, ".local", "state")
	}
	dir := filepath.Join(xdg, "ccdash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func DBPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ccdash.sqlite"), nil
}

// TokenPath is the loopback shared-secret file. Kept here (rather than only in
// internal/auth) so the fire-and-forget hook script generator can bake the
// absolute path in and read the current token at runtime.
func TokenPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "token"), nil
}

// HookScriptPath is the POSIX-sh forwarder that non-blocking Claude Code hooks
// exec. It POSTs the event to the collector in the background so a stopped or
// hung ccdash never stalls the session. Written by `ccdash install-hooks`.
func HookScriptPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "hook.sh"), nil
}

// StatusLineScriptPath is the relay ccdash puts in Claude Code's statusLine:
// it forwards the status JSON to the collector, then runs the operator's
// own statusLine command. StatusLineOrigPath keeps that original setting so
// uninstall can put it back. Written by `ccdash install-hooks` /
// `ccdash install-statusline`.
func StatusLineScriptPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "statusline.sh"), nil
}

func StatusLineOrigPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "statusline.orig.json"), nil
}

func ClaudeUserSettingsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

func AccountsConfigPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "accounts.json"), nil
}
