package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/claudecfg"
	"github.com/TakumaNakagame/ccdash/internal/clientcfg"
	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/hookcfg"
	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/mcpserver"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/paths"
	"github.com/TakumaNakagame/ccdash/internal/selfupdate"
	"github.com/TakumaNakagame/ccdash/internal/server"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/store"
	"github.com/TakumaNakagame/ccdash/internal/tui"
	"github.com/TakumaNakagame/ccdash/internal/wrapper"
)

// remoteFlags backs the -r/--remote, --remote-url, --token-file and
// --ssh-target persistent flags. They're defined once on the root command
// and shared (by pointer) with every subcommand that can talk to a Store,
// so cobra fills the same struct regardless of whether the operator ran
// `ccdash -r` or `ccdash sessions -r` / `ccdash tui --remote-url ...`.
type remoteFlags struct {
	// remoteEnabled is -r/--remote: use the remote collector configured in
	// $XDG_CONFIG_HOME/ccdash/config.json (written by `ccdash remote set`).
	remoteEnabled bool
	// remoteURL is --remote-url: an explicit collector origin that both
	// implies remote mode and overrides the configured url.
	remoteURL string
	tokenFile string
	sshTarget string
}

// wantsRemote reports whether this invocation asked for remote mode at all
// — via -r or via an explicit --remote-url.
func (rf *remoteFlags) wantsRemote() bool {
	return rf.remoteEnabled || rf.remoteURL != ""
}

func Root(version string) *cobra.Command {
	var keepServer bool
	var showVersion bool
	var initialGroup, initialView string
	rf := &remoteFlags{}
	root := &cobra.Command{
		Use:     "ccdash",
		Short:   "Local dashboard for Claude Code sessions",
		Version: version,
		Long: `ccdash is a local TUI dashboard for monitoring multiple Claude Code sessions.

Quick start:
  1) ccdash setup          (one-time: hooks, MCP server, the status rule)
  2) ccdash               (opens the dashboard; embeds the server while open)

The default 'ccdash' command opens the TUI. If no collector is already
listening on 127.0.0.1:9123, ccdash spawns one in the same process and tears
it down when you quit the TUI — so a single command is enough.

Pass --keep-server (-k) to spawn a detached server that keeps running after
the TUI exits, so events are captured even while you're not watching. Use
'ccdash server' for a foreground collector (e.g. as a systemd user unit).

Remote mode: configure a collector on another host once with
'ccdash remote set --url http://host:9123 ...' and then run 'ccdash -r'
(see docs/remote-mode.md). In that mode ccdash never opens a local DB or
spawns a collector — everything goes over HTTP.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if showVersion {
				fmt.Println(version)
				return nil
			}
			return restartIfAsked(runTUI(cmd.Context(), keepServer, initialGroup, initialView, rf))
		},
	}
	root.Flags().BoolVarP(&keepServer, "keep-server", "k", false,
		"keep a detached collector running after the TUI exits")
	root.Flags().BoolVar(&showVersion, "version", false, "print version and exit")
	root.Flags().StringVar(&initialGroup, "group", "",
		"lock the dashboard to a single group (repo or user-named); hides the tab strip and disables group cycling")
	root.Flags().StringVar(&initialView, "view", "", "start with this View (its name; \"all\" = everything) instead of the one picked last")
	// --tab is the legacy spelling. Keep it accepted (hidden in --help) so
	// existing scripts don't break, but encourage the new name.
	root.Flags().StringVar(&initialGroup, "tab", "", "deprecated alias for --group")
	_ = root.Flags().MarkHidden("tab")
	root.PersistentFlags().BoolVarP(&rf.remoteEnabled, "remote", "r", false,
		"use the remote collector configured via `ccdash remote set` (~/.config/ccdash/config.json)")
	root.PersistentFlags().StringVar(&rf.remoteURL, "remote-url", "",
		"remote collector URL, e.g. http://192.168.1.50:9123 (implies -r; overrides the configured url)")
	root.PersistentFlags().StringVar(&rf.tokenFile, "token-file", "",
		"path to the remote collector's token file (overrides config; falls back to $CCDASH_TOKEN)")
	root.PersistentFlags().StringVar(&rf.sshTarget, "ssh-target", "",
		"user@host for ssh attach/new-session in remote mode (overrides config; default: URL hostname)")
	root.AddCommand(serverCmd())
	root.AddCommand(claudeCmd())
	root.AddCommand(sessionsCmd(rf))
	root.AddCommand(tasksCmd(rf))
	root.AddCommand(trustCmd(rf))
	root.AddCommand(briefCmd(rf))
	root.AddCommand(roleCmd(rf))
	root.AddCommand(ignoreCmd(rf))
	root.AddCommand(workdirsCmd())
	root.AddCommand(senderCmd())
	root.AddCommand(eventsCmd(rf))
	root.AddCommand(approvalsCmd(rf))
	root.AddCommand(setupCmd())
	root.AddCommand(installHooksCmd())
	root.AddCommand(uninstallHooksCmd())
	root.AddCommand(installStatusLineCmd())
	root.AddCommand(uninstallStatusLineCmd())
	root.AddCommand(tuiCmd(rf))
	root.AddCommand(remoteCmd())
	root.AddCommand(hubCmd())
	root.AddCommand(webCmd())
	root.AddCommand(updateCmd(version))
	root.AddCommand(restartCmd(rf))
	root.AddCommand(mcpCmd(rf, version))
	root.AddCommand(handoffMCPCmd(rf, version), grokMCPCmd(rf, version))
	return root
}

// resolveRemote combines the -r/--remote-url/--token-file/--ssh-target
// flags with the client config file (clientcfg) into a remoteConfig, or
// (nil, nil) when remote mode wasn't requested at all — the signal for
// "stay in local mode".
//
// Precedence for every field: explicit flag > config file > (for the token
// only) $CCDASH_TOKEN env > error. The config file is optional as long as
// the flags cover the URL; a MALFORMED config file is always an error, even
// with overriding flags, so a broken file never gets silently ignored.
func resolveRemote(rf *remoteFlags) (*remoteConfig, error) {
	if !rf.wantsRemote() {
		return nil, nil
	}
	var fileCfg clientcfg.Remote
	cfg, err := clientcfg.Load()
	switch {
	case err == nil:
		fileCfg = cfg.Remote
	case errors.Is(err, clientcfg.ErrNotFound):
		// Not configured — fine if the flags carry everything we need.
	default:
		return nil, err
	}

	rawURL := rf.remoteURL
	if rawURL == "" {
		rawURL = fileCfg.URL
	}
	if rawURL == "" {
		cfgPath, _ := clientcfg.Path()
		return nil, fmt.Errorf(`remote mode requested but no remote is configured — run:
  ccdash remote set --url http://HOST:9123 [--token-file PATH] [--ssh-target user@host]
first (writes %s), or pass --remote-url explicitly`, cfgPath)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("remote URL must be a full URL like http://192.168.1.50:9123, got %q", rawURL)
	}
	token, err := resolveToken(rf, fileCfg, rawURL)
	if err != nil {
		return nil, err
	}
	sshTarget := rf.sshTarget
	if sshTarget == "" {
		sshTarget = fileCfg.SSHTarget
	}
	if sshTarget == "" {
		sshTarget = u.Hostname()
	}
	return &remoteConfig{
		baseURL:   strings.TrimRight(rawURL, "/"),
		token:     token,
		sshTarget: sshTarget,
	}, nil
}

// resolveToken implements the documented resolution order: --token-file
// flag, then the config file's token_file, then $CCDASH_TOKEN, then a
// helpful error pointing at scp-ing the server's token file (it never
// invents or fetches one on its own — the operator must have the
// collector's actual secret).
func resolveToken(rf *remoteFlags, fileCfg clientcfg.Remote, remoteURL string) (string, error) {
	readTokenFile := func(path, source string) (string, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s %s: %w", source, path, err)
		}
		if tok := strings.TrimSpace(string(b)); tok != "" {
			return tok, nil
		}
		return "", fmt.Errorf("%s %s is empty", source, path)
	}
	switch {
	case rf.tokenFile != "":
		return readTokenFile(rf.tokenFile, "--token-file")
	case fileCfg.TokenFile != "":
		return readTokenFile(fileCfg.TokenFile, "configured token_file")
	case os.Getenv("CCDASH_TOKEN") != "":
		return strings.TrimSpace(os.Getenv("CCDASH_TOKEN")), nil
	default:
		return "", fmt.Errorf(`remote mode needs the collector's token: run `+"`ccdash remote set --token-file <path>`"+`, pass --token-file, or set $CCDASH_TOKEN — copying it over first, e.g.:
  scp <server-host>:~/.local/state/ccdash/token ~/.config/ccdash/collector.token
  ccdash remote set --url %s --token-file ~/.config/ccdash/collector.token`, remoteURL)
	}
}

type remoteConfig struct {
	baseURL   string
	token     string
	sshTarget string
}

// remoteCmd is the `ccdash remote` group: set (write/merge the client
// config) and show (print the effective remote config with sources).
func remoteCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "remote",
		Short: "Configure the remote collector used by -r",
	}
	c.AddCommand(remoteSetCmd())
	c.AddCommand(remoteShowCmd())
	return c
}

func remoteSetCmd() *cobra.Command {
	var urlFlag, tokenFile, sshTarget string
	c := &cobra.Command{
		Use:   "set",
		Short: "Write the remote collector config (~/.config/ccdash/config.json)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if urlFlag == "" && tokenFile == "" && sshTarget == "" {
				return fmt.Errorf("nothing to set: pass at least one of --url / --token-file / --ssh-target")
			}
			// Merge over the existing config so `remote set --token-file`
			// doesn't wipe a previously-set url. A missing file starts from
			// zero; a malformed file errors instead of being clobbered.
			cfg, err := clientcfg.Load()
			if err != nil && !errors.Is(err, clientcfg.ErrNotFound) {
				return fmt.Errorf("%w — fix or delete it, then re-run remote set", err)
			}
			if urlFlag != "" {
				u, err := url.Parse(urlFlag)
				if err != nil || u.Scheme == "" || u.Host == "" {
					return fmt.Errorf("--url must be a full URL like http://192.168.1.50:9123, got %q", urlFlag)
				}
				cfg.Remote.URL = strings.TrimRight(urlFlag, "/")
			}
			if tokenFile != "" {
				abs, err := expandUserPath(tokenFile)
				if err != nil {
					return err
				}
				if _, err := os.Stat(abs); err != nil {
					// Not fatal — the operator may scp the token afterwards —
					// but say so now rather than at first -r use.
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: token file %s is not readable yet: %v\n", abs, err)
				}
				cfg.Remote.TokenFile = abs
			}
			if sshTarget != "" {
				cfg.Remote.SSHTarget = sshTarget
			}
			if err := clientcfg.Save(cfg); err != nil {
				return err
			}
			path, _ := clientcfg.Path()
			fmt.Printf("remote config written → %s\n", path)
			return printRemoteConfig(cfg)
		},
	}
	c.Flags().StringVar(&urlFlag, "url", "", "collector origin, e.g. http://192.168.1.50:9123")
	c.Flags().StringVar(&tokenFile, "token-file", "", "path to a local copy of the collector's token")
	c.Flags().StringVar(&sshTarget, "ssh-target", "", "user@host for ssh attach (default: URL hostname)")
	return c
}

func remoteShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Print the effective remote config and where it comes from",
		RunE: func(cmd *cobra.Command, args []string) error {
			path, _ := clientcfg.Path()
			cfg, err := clientcfg.Load()
			if errors.Is(err, clientcfg.ErrNotFound) {
				fmt.Printf("no remote configured (%s missing)\nrun: ccdash remote set --url http://HOST:9123 [--token-file PATH] [--ssh-target user@host]\n", path)
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Printf("config file: %s\n", path)
			return printRemoteConfig(cfg)
		},
	}
}

// printRemoteConfig renders the effective remote settings. It never prints
// token CONTENTS — only the file path the token would be read from.
func printRemoteConfig(cfg clientcfg.Config) error {
	r := cfg.Remote
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if r.URL != "" {
		fmt.Fprintf(tw, "url\t%s\t(config)\n", r.URL)
	} else {
		fmt.Fprintf(tw, "url\t(not set)\t— -r will error until set\n")
	}
	switch {
	case r.TokenFile != "":
		fmt.Fprintf(tw, "token_file\t%s\t(config; contents never printed)\n", r.TokenFile)
	case os.Getenv("CCDASH_TOKEN") != "":
		fmt.Fprintf(tw, "token\t(from $CCDASH_TOKEN env)\t\n")
	default:
		fmt.Fprintf(tw, "token_file\t(not set)\t— will fall back to $CCDASH_TOKEN, else error\n")
	}
	switch {
	case r.SSHTarget != "":
		fmt.Fprintf(tw, "ssh_target\t%s\t(config)\n", r.SSHTarget)
	case r.URL != "":
		if u, err := url.Parse(r.URL); err == nil {
			fmt.Fprintf(tw, "ssh_target\t%s\t(derived from url hostname)\n", u.Hostname())
		}
	default:
		fmt.Fprintf(tw, "ssh_target\t(not set)\t— derives from url hostname once set\n")
	}
	return tw.Flush()
}

// expandUserPath resolves a leading ~ and relative paths to an absolute
// path, so the config file always stores something usable from any cwd.
func expandUserPath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	return filepath.Abs(p)
}

// openStore resolves remote mode (if requested) into a store.Store;
// otherwise it opens the local DB and wraps it. closeFn releases whatever
// resource was acquired (a no-op for remote — there's no local handle to
// close).
func openStore(rf *remoteFlags) (store.Store, func(), error) {
	rc, err := resolveRemote(rf)
	if err != nil {
		return nil, nil, err
	}
	if rc != nil {
		return store.NewRemote(rc.baseURL, rc.token), func() {}, nil
	}
	d, err := openDB()
	if err != nil {
		return nil, nil, err
	}
	return store.NewLocal(d), func() { _ = d.Close() }, nil
}

// savedUpdateChannel reads the update_channel setting from the local DB,
// falling back to stable when there's none (or no DB).
func savedUpdateChannel(ctx context.Context) string {
	d, err := openDB()
	if err != nil {
		return "stable"
	}
	defer d.Close()
	s, _ := settings.Load(ctx, store.NewLocal(d))
	return s.UpdateChannel
}

func updateCmd(currentVersion string) *cobra.Command {
	var channelFlag string
	c := &cobra.Command{
		Use:   "update",
		Short: "Replace this binary with the latest GitHub release",
		Long: `Update ccdash from a GitHub release.

stable picks the latest tagged release that is not flagged as a
pre-release; dev (alias: beta / pre / prerelease) includes pre-release
tags (rc builds) before they're promoted to stable.

Without --channel it follows this machine's default channel (stable unless
changed), which the TUI's update check and settings → Update ccdash use
too. Set it with:

  ccdash update channel dev     # or: stable; no argument prints it`,
		RunE: func(cmd *cobra.Command, args []string) error {
			source := "--channel"
			if !cmd.Flags().Changed("channel") {
				channelFlag, source = savedUpdateChannel(cmd.Context()), "default"
			}
			channel, err := selfupdate.ParseChannel(channelFlag)
			if err != nil {
				return err
			}
			fmt.Printf("ccdash: current version %s (channel %s, %s)\n", currentVersion, channel, source)
			res, err := selfupdate.Run(cmd.Context(), currentVersion, channel)
			if err != nil {
				return err
			}
			if res.NoOp {
				fmt.Printf("ccdash: %s\n", res.Reason)
				return nil
			}
			fmt.Printf("ccdash: upgraded to %s\n", res.NewVersion)
			fmt.Printf("ccdash: replaced %s\n", res.BinaryPath)
			// Print the release notes for the new tag so the operator
			// knows what just changed. Best-effort — a probe failure
			// (rate limit / offline) is silent.
			if notes, err := selfupdate.ReleaseInfo(cmd.Context(), res.NewVersion); err == nil && notes != "" {
				fmt.Println()
				fmt.Printf("--- release notes for %s ---\n", res.NewVersion)
				fmt.Println(notes)
			}
			if pingServer(fmt.Sprintf("%s:%d", paths.DefaultHost, paths.DefaultPort)) {
				fmt.Println()
				fmt.Println("ccdash: the running collector still runs the old version. `ccdash restart` restarts it")
				fmt.Println("        once no hosted session is busy (they are all resumed).")
			}
			// A portal linked to that collector is its own process: restarting
			// the collector leaves it serving the old portal.
			if st, ok := runningWeb(); ok && st.Collector != webEmbedded {
				fmt.Println()
				fmt.Printf("ccdash: ccdash web (%s) still serves the old portal. `ccdash web restart` restarts it.\n", st.URL)
			}
			return nil
		},
	}
	c.Flags().StringVar(&channelFlag, "channel", "stable",
		"release channel for this run: 'stable' for tagged releases, 'dev' to include pre-releases (default: the saved default channel)")
	c.AddCommand(updateChannelCmd(), updateAutoCmd())
	return c
}

// updateAutoCmd shows or sets the auto_update setting: the collector
// updates itself once a night and restarts when idle.
func updateAutoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "auto [off|stable|dev]",
		Short: "Show or set the nightly self-update (off / stable / dev)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			st := store.NewLocal(d)
			cur, _ := settings.Load(cmd.Context(), st)
			if len(args) == 0 {
				fmt.Println(cur.AutoUpdate)
				return nil
			}
			v := strings.ToLower(strings.TrimSpace(args[0]))
			if v != "off" {
				ch, err := selfupdate.ParseChannel(v)
				if err != nil {
					return err
				}
				v = string(ch)
			}
			if _, err := settings.Set(cmd.Context(), st, cur, "auto_update", v); err != nil {
				return err
			}
			if v == "off" {
				fmt.Println("ccdash: nightly self-update is off (the portal's Update button still works)")
			} else {
				fmt.Printf("ccdash: the collector now updates itself every night (03:00–05:00) from the %s channel and restarts once no hosted session is busy\n", v)
			}
			return nil
		},
	}
}

// updateChannelCmd shows or sets the default update channel (the
// update_channel setting).
func updateChannelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "channel [stable|dev]",
		Short: "Show or set the default update channel (stable / dev)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				fmt.Println(savedUpdateChannel(cmd.Context()))
				return nil
			}
			ch, err := selfupdate.ParseChannel(args[0])
			if err != nil {
				return err
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			st := store.NewLocal(d)
			cur, _ := settings.Load(cmd.Context(), st)
			if _, err := settings.Set(cmd.Context(), st, cur, "update_channel", string(ch)); err != nil {
				return err
			}
			fmt.Printf("ccdash: default update channel is now %s (ccdash update, the TUI's update check and settings → Update ccdash follow it)\n", ch)
			return nil
		},
	}
}

func serverCmd() *cobra.Command {
	var addr string
	var listen string
	c := &cobra.Command{
		Use:   "server",
		Short: "Run the HTTP hook collector",
		Long: `Run the HTTP hook collector in the foreground.

By default it binds to 127.0.0.1 only — see --listen to opt into remote
mode by binding a LAN/Tailscale address so a TUI on another host can reach
it with 'ccdash --remote http://<this-host>:9123'.

With a non-loopback --listen the collector ALSO keeps a listener on
127.0.0.1:<port>: Claude Code's installed hooks and the local TUI always
talk to loopback, remote clients use the --listen address.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			bindAddr := addr
			if listen != "" {
				bindAddr = listen
			}
			if err := checkBindSafety(bindAddr); err != nil {
				return err
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			ctx, cancel := signalContext(cmd.Context())
			defer cancel()
			stopTracing := startTracing(ctx, "ccdash-collector")
			defer stopTracing()
			s := server.New(d, bindAddr)
			s.CanRestart = true
			// server.pid: lets a TUI stop this server if it ever stops
			// answering /shutdown (killStaleServer).
			s.OnListening = func() { saveServerPID(os.Getpid(), bindAddr) }
			err = s.ListenAndServe(ctx)
			if errors.Is(err, server.ErrRestart) {
				// POST /api/restart: the hosted sessions are saved and their
				// PTYs closed; come back as the (possibly updated) binary,
				// which resumes them.
				_ = d.Close()
				stopTracing()
				return reexecSelf()
			}
			removeServerPID(os.Getpid())
			return err
		},
	}
	c.Flags().StringVar(&addr, "addr", fmt.Sprintf("%s:%d", paths.DefaultHost, paths.DefaultPort), "bind address")
	// --addr predates --listen and names the same bind; keep it working for
	// existing scripts but steer everyone to --listen (MarkDeprecated also
	// hides it from --help and prints a notice when used).
	_ = c.Flags().MarkDeprecated("addr", "use --listen instead")
	c.Flags().StringVar(&listen, "listen", "",
		"bind a non-default address for remote mode, e.g. 0.0.0.0:9123 or 192.168.1.50:9123 "+
			"(opt-in; overrides --addr; non-loopback also keeps a 127.0.0.1 listener for hooks; "+
			"see docs/remote-mode.md / docs/security.md)")
	c.AddCommand(serverStopCmd())
	return c
}

func serverStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Gracefully shut down the running ccdash server",
		RunE: func(cmd *cobra.Command, args []string) error {
			addr := fmt.Sprintf("%s:%d", paths.DefaultHost, paths.DefaultPort)
			tok, err := loadToken()
			if err != nil {
				return fmt.Errorf("load token: %w", err)
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost,
				"http://"+addr+"/shutdown", nil)
			if err != nil {
				return err
			}
			req.Header.Set("X-Ccdash-Token", tok)
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			if err != nil {
				return fmt.Errorf("shutdown: %w", err)
			}
			resp.Body.Close()
			fmt.Println("server stop requested")
			return nil
		},
	}
}

// checkBindSafety refuses to bind a non-loopback address unless a real auth
// token already exists on disk, and always logs a loud warning first. The
// embedded/managed collector never reaches this path — it's always
// paths.DefaultHost — this only guards the explicit `ccdash server --listen`
// opt-in.
func checkBindSafety(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad bind address %q: %w", addr, err)
	}
	if isLoopbackHost(host) {
		return nil
	}
	log.Printf("ccdash: WARNING binding to non-loopback address %s. Any host that can reach "+
		"this address AND knows the auth token can read every session's prompts/tool calls and "+
		"approve/deny tool calls on your behalf. Intended for a trusted LAN or Tailscale/VPN only — "+
		"there is no TLS in v1. See docs/security.md before exposing this further (e.g. on the "+
		"open internet or a shared/untrusted network).", addr)
	if _, err := auth.Load(); err != nil {
		tp := "$XDG_STATE_HOME/ccdash/token"
		if dir, derr := paths.StateDir(); derr == nil {
			tp = filepath.Join(dir, "token")
		}
		return fmt.Errorf("refusing to bind non-loopback %s: no auth token found yet (%s): "+
			"run `ccdash server` locally once (or `ccdash install-hooks`) to create it, then retry --listen", addr, tp)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "" {
		// ":9123" is a wildcard bind (0.0.0.0) — it accepts traffic from
		// every interface, so it must go through the same warning + token
		// guard as an explicit non-loopback address.
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A non-IP, non-"localhost" hostname: be conservative and treat it
		// as non-loopback rather than risk silently trusting something like
		// a LAN-resolvable name.
		return false
	}
	if ip.IsUnspecified() {
		// "0.0.0.0" / "::" — wildcard, same reasoning as the empty host.
		return false
	}
	return ip.IsLoopback()
}

func claudeCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "claude [-- args...]",
		Short: "Run claude with extra metadata (tmux pane, wrapper pid)",
		Long: `Optional wrapper around 'claude'. ccdash observes plain 'claude' invocations
just fine via the installed hooks; use this command only when you want
ccdash to also record tmux pane / session and the wrapper PID.`,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return wrapper.Exec(cmd.Context(), args)
		},
	}
	return c
}

// mcpCmd serves ccdash's MCP tools on stdio, for
// `claude mcp add ccdash -- ccdash mcp` (add -r to read a remote collector).
func mcpCmd(rf *remoteFlags, version string) *cobra.Command {
	var readOnly bool
	var hubURL, sender string
	var agent string
	c := &cobra.Command{
		Use:   "mcp",
		Short: "Let Claude see and organize ccdash (projects, sessions, status) as an MCP server (stdio)",
		Long: `Runs a Model Context Protocol server on stdin/stdout so Claude Code can see what
ccdash sees — projects, sessions, what needs you, a session's recent conversation — and
organize it: put sessions into projects, create / rename / merge projects, recolor them,
retitle and archive sessions, and start a new claude session in a directory (like 'n').
It never stops claude or answers approvals; --read-only keeps only the viewing tools. Register it once with:

  claude mcp add --scope user ccdash -- ccdash mcp

(append -r to read the remote collector configured with 'ccdash remote set').
When this machine is joined to a hub ('ccdash hub join'), sessions carry a "url" that
opens their chat in the hub portal — or, failing that, in a running 'ccdash web';
--hub-url sets or overrides that origin. Once the operator turns on this machine's
"other machines" access in the hub portal, the tools also reach the other joined
machines (host argument, list_hosts) through the hub.

--sender <name> runs it for a front end that is no claude session (behind an
MCP gateway): the caller is that outside sender ('ccdash sender add'), its
token in $CCDASH_SENDER_TOKEN, the collector --remote-url (or 'ccdash remote
set'). It offers overview / list_projects / list_sessions / get_session and
start_session / my_sessions / tell_session for the sessions it starts
(docs/decisions/0014-mcp-as-sender.md).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// stdout carries the protocol; keep logs off it.
			log.SetOutput(os.Stderr)
			if sender != "" {
				return runSenderMCP(cmd.Context(), rf, version, sender, hubURL)
			}
			if agent != "" && agent != "claude" && agent != model.AgentCodex {
				return fmt.Errorf("--agent must be claude or codex")
			}
			st, closeFn, err := openStore(rf)
			if err != nil {
				return err
			}
			defer closeFn()
			var fleet *mcpserver.Fleet
			if hc, err := hubcfg.Load(); err == nil {
				if hubURL == "" {
					hubURL = hc.URL
				}
				// Other hosts through the hub (peer access, turned on per
				// device in the portal). Not with -r: "this machine" would
				// be the remote collector, which the hub token isn't.
				if !rf.wantsRemote() {
					fleet = mcpserver.NewFleet(hc.URL, hc.Token)
				}
			}
			if hubURL == "" {
				hubURL = localPortalURL() // a machine on 'ccdash web' only
			}
			srv := mcpserver.New(st, version, readOnly).WithHubURL(hubURL)
			if fleet != nil {
				srv = srv.WithFleet(fleet)
			}
			if fleet == nil && !rf.wantsRemote() {
				// Joined after this server started: found on a later call.
				srv = srv.WithRejoin(func() (*mcpserver.Fleet, string) {
					hc, err := hubcfg.Load()
					if err != nil {
						return nil, ""
					}
					return mcpserver.NewFleet(hc.URL, hc.Token), hc.URL
				})
			}
			if agent == model.AgentCodex {
				tag, _ := strconv.Atoi(os.Getenv("CCDASH_WRAPPER_PID"))
				srv = srv.WithCodex(tag)
			}
			return srv.Serve(cmd.Context(), os.Stdin, os.Stdout)
		},
	}
	c.Flags().BoolVar(&readOnly, "read-only", false, "only offer the viewing tools")
	c.Flags().StringVar(&hubURL, "hub-url", "", "hub origin for session links (default: the hub this machine joined)")
	c.Flags().StringVar(&agent, "agent", "", "the agent it runs under: claude, or codex (only set_status and messages to its parent; ccdash passes it to the Codex sessions it hosts)")
	c.Flags().StringVar(&sender, "sender", "", "act as this registered outside sender (token in $CCDASH_SENDER_TOKEN; needs a remote collector)")
	return c
}

// runSenderMCP is `ccdash mcp --sender`: a store.Sender on the remote
// collector, checked against the name before anything is served.
func runSenderMCP(ctx context.Context, rf *remoteFlags, version, name, hubURL string) error {
	if !model.ValidSenderName(name) {
		return fmt.Errorf("--sender: %q is not a sender name", name)
	}
	tok := strings.TrimSpace(os.Getenv("CCDASH_SENDER_TOKEN"))
	if !strings.HasPrefix(tok, auth.SenderTokenPrefix) {
		return fmt.Errorf("--sender needs the sender's token (%s…) in $CCDASH_SENDER_TOKEN", auth.SenderTokenPrefix)
	}
	rawURL := rf.remoteURL
	if rawURL == "" {
		if cfg, err := clientcfg.Load(); err == nil {
			rawURL = cfg.Remote.URL
		}
	}
	if rawURL == "" {
		rawURL = "http://" + net.JoinHostPort(paths.DefaultHost, strconv.Itoa(paths.DefaultPort))
	}
	st := store.NewSender(rawURL, tok)
	who, err := st.Whoami(ctx)
	if err != nil {
		return fmt.Errorf("--sender: the collector at %s doesn't take this token (is the sender registered there, and is it up to date?): %w", rawURL, err)
	}
	if who.Name != name {
		return fmt.Errorf("--sender %s: the token belongs to sender %q", name, who.Name)
	}
	return mcpserver.New(st, version, false).WithHubURL(hubURL).WithSender(name).Serve(ctx, os.Stdin, os.Stdout)
}

// trustCmd edits the trusted_dirs setting: folders under which ccdash marks
// a cwd trusted in ~/.claude.json before starting claude there.
func trustCmd(rf *remoteFlags) *cobra.Command {
	var remove bool
	c := &cobra.Command{
		Use:   "trust [dir...]",
		Short: "List / add / remove trusted folders (claude started under them skips the folder-trust question)",
		Long: `Folders listed here (and everything under them) are marked trusted in
~/.claude.json before ccdash starts claude there ('n', the portal, MCP start_session),
so a brand-new folder doesn't stop at Claude Code's "do you trust this folder?" question.

  ccdash trust                          # list
  ccdash trust ~/src  # add
  ccdash trust --remove ~/old           # remove

Same as "Trusted folders" on the TUI settings page.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, closeFn, err := openStore(rf)
			if err != nil {
				return err
			}
			defer closeFn()
			ctx := cmd.Context()
			cfg, err := settings.Load(ctx, st)
			if err != nil {
				return err
			}
			cur := claudecfg.SplitRoots(cfg.TrustedDirs)
			if len(args) > 0 {
				for _, a := range args {
					abs := claudecfg.SplitRoots(a)
					if len(abs) == 0 {
						if p, err := filepath.Abs(a); err == nil {
							abs = []string{p}
						}
					}
					for _, d := range abs {
						cur = slices.DeleteFunc(cur, func(x string) bool { return x == d })
						if !remove {
							cur = append(cur, d)
						}
					}
				}
				if _, err := settings.Set(ctx, st, cfg, "trusted_dirs", strings.Join(cur, ", ")); err != nil {
					return err
				}
			}
			if len(cur) == 0 {
				fmt.Println("(no trusted folders)")
			}
			for _, d := range cur {
				fmt.Println(d)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&remove, "remove", false, "remove the given folders instead of adding them")
	return c
}

func sessionsCmd(rf *remoteFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "sessions",
		Short: "List sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, closeFn, err := openStore(rf)
			if err != nil {
				return err
			}
			defer closeFn()
			ss, err := st.ListSessions(cmd.Context(), false)
			if err != nil {
				return err
			}
			if len(ss) == 0 {
				fmt.Println("(no sessions)")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "REF\tSTATUS\tSESSION\tTITLE\tCWD\tBRANCH\tLAST_SEEN\tPENDING")
			for _, s := range ss {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n",
					s.Ref(),
					s.Status,
					shortID(s.SessionID),
					shorten(s.DisplayTitle(), 40),
					shorten(s.Cwd, 40),
					s.Branch,
					humanTime(s.LastSeen),
					s.PendingCount,
				)
			}
			return tw.Flush()
		},
	}
}

func eventsCmd(rf *remoteFlags) *cobra.Command {
	var limit int
	c := &cobra.Command{
		Use:   "events <session_id>",
		Short: "List events for a session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rf.wantsRemote() {
				// Without this guard the command would open (and create!)
				// the LOCAL empty DB and print nothing — which reads like
				// the remote collector lost the data.
				return fmt.Errorf("events does not support remote mode (-r) yet; run it on the collector host")
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			es, err := d.ListEvents(cmd.Context(), args[0], limit)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TIME\tTYPE\tTOOL\tSUMMARY")
			for _, e := range es {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
					e.Timestamp.Local().Format("15:04:05"),
					e.EventType,
					e.Tool,
					shorten(e.Summary, 100),
				)
			}
			return tw.Flush()
		},
	}
	c.Flags().IntVar(&limit, "limit", 200, "max events to show")
	return c
}

func approvalsCmd(rf *remoteFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "approvals",
		Short: "List pending permission requests",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, closeFn, err := openStore(rf)
			if err != nil {
				return err
			}
			defer closeFn()
			as, err := st.ListPendingApprovals(cmd.Context())
			if err != nil {
				return err
			}
			if len(as) == 0 {
				fmt.Println("(no pending approvals)")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tSESSION\tTOOL\tINPUT\tWAITING")
			for _, a := range as {
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n",
					a.ID,
					shortID(a.SessionID),
					a.Tool,
					shorten(string(a.ToolInput), 100),
					humanDuration(time.Since(a.Timestamp)),
				)
			}
			return tw.Flush()
		},
	}
}

func installHooksCmd() *cobra.Command {
	var dryRun, forCodex bool
	var settingsPath string
	c := &cobra.Command{
		Use:   "install-hooks",
		Short: "Add ccdash HTTP hooks to ~/.claude/settings.json",
		RunE: func(cmd *cobra.Command, args []string) error {
			if forCodex {
				return installCodexHooks(settingsPath, dryRun)
			}
			in, err := hookcfg.DefaultInstall()
			if err != nil {
				return err
			}
			if settingsPath != "" {
				in.Path = settingsPath
			}
			in.DryRun = dryRun
			changed, err := in.Apply()
			if err != nil {
				return err
			}
			if dryRun {
				return nil
			}
			if changed {
				fmt.Printf("hooks installed → %s\n", in.Path)
			} else {
				fmt.Println("no changes")
			}
			fmt.Println()
			fmt.Println("Next steps:")
			fmt.Println("  1) start the collector:  ccdash server")
			fmt.Println("  2) run claude as usual — sessions will appear in `ccdash`")
			return nil
		},
	}
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print merged settings.json to stdout instead of writing")
	c.Flags().StringVar(&settingsPath, "settings", "", "override settings.json path (default: ~/.claude/settings.json)")
	c.Flags().BoolVar(&forCodex, "codex", false, "install into Codex's hooks.json instead ($CODEX_HOME or ~/.codex)")
	return c
}

func installCodexHooks(path string, dryRun bool) error {
	in, err := hookcfg.DefaultCodexInstall()
	if err != nil {
		return err
	}
	if path != "" {
		in.Path = path
	}
	in.DryRun = dryRun
	changed, err := in.ApplyCodex()
	if err != nil || dryRun {
		return err
	}
	if !changed {
		fmt.Println("no changes")
		return nil
	}
	fmt.Printf("hooks installed → %s\n", in.Path)
	fmt.Println("Codex runs them only after you trust them: start `codex` once and answer \"Hooks need review\" (or use /hooks).")
	return nil
}

func uninstallHooksCmd() *cobra.Command {
	var settingsPath string
	var forCodex bool
	c := &cobra.Command{
		Use:   "uninstall-hooks",
		Short: "Remove ccdash HTTP hooks from ~/.claude/settings.json",
		RunE: func(cmd *cobra.Command, args []string) error {
			if forCodex {
				in, err := hookcfg.DefaultCodexInstall()
				if err != nil {
					return err
				}
				if settingsPath != "" {
					in.Path = settingsPath
				}
				return in.RemoveCodex()
			}
			in, err := hookcfg.DefaultInstall()
			if err != nil {
				return err
			}
			if settingsPath != "" {
				in.Path = settingsPath
			}
			if err := in.Remove(); err != nil {
				return err
			}
			fmt.Printf("hooks removed from %s\n", in.Path)
			return nil
		},
	}
	c.Flags().StringVar(&settingsPath, "settings", "", "override settings.json path")
	c.Flags().BoolVar(&forCodex, "codex", false, "remove from Codex's hooks.json instead")
	return c
}

// installStatusLineCmd installs just the status line relay (install-hooks
// includes it): the portal's status line then shows the values Claude Code
// itself reports, while the terminal keeps the operator's own status line.
func installStatusLineCmd() *cobra.Command {
	var dryRun bool
	var settingsPath string
	c := &cobra.Command{
		Use:   "install-statusline",
		Short: "Relay Claude Code's status line data to ccdash (keeps your own statusLine command)",
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := hookcfg.DefaultInstall()
			if err != nil {
				return err
			}
			if settingsPath != "" {
				in.Path = settingsPath
			}
			in.DryRun = dryRun
			if err := in.InstallStatusLine(); err != nil {
				return err
			}
			if !dryRun {
				fmt.Printf("status line relay installed → %s (restart claude sessions to pick it up)\n", in.Path)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print merged settings.json to stdout instead of writing")
	c.Flags().StringVar(&settingsPath, "settings", "", "override settings.json path (default: ~/.claude/settings.json)")
	return c
}

func uninstallStatusLineCmd() *cobra.Command {
	var settingsPath string
	c := &cobra.Command{
		Use:   "uninstall-statusline",
		Short: "Remove the status line relay and restore your own statusLine setting",
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := hookcfg.DefaultInstall()
			if err != nil {
				return err
			}
			if settingsPath != "" {
				in.Path = settingsPath
			}
			if err := in.RemoveStatusLine(); err != nil {
				return err
			}
			fmt.Printf("status line restored in %s\n", in.Path)
			return nil
		},
	}
	c.Flags().StringVar(&settingsPath, "settings", "", "override settings.json path")
	return c
}

func tuiCmd(rf *remoteFlags) *cobra.Command {
	var keepServer bool
	var initialGroup, initialView string
	c := &cobra.Command{
		Use:   "tui",
		Short: "Open the dashboard TUI",
		RunE: func(cmd *cobra.Command, args []string) error {
			return restartIfAsked(runTUI(cmd.Context(), keepServer, initialGroup, initialView, rf))
		},
	}
	c.Flags().BoolVarP(&keepServer, "keep-server", "k", false,
		"keep a detached collector running after the TUI exits")
	c.Flags().StringVar(&initialGroup, "group", "",
		"lock the dashboard to a single group")
	c.Flags().StringVar(&initialView, "view", "", "start with this View instead of the one picked last")
	c.Flags().StringVar(&initialGroup, "tab", "", "deprecated alias for --group")
	_ = c.Flags().MarkHidden("tab")
	return c
}

func runTUI(ctx context.Context, _ bool, lockGroup, view string, rf *remoteFlags) error {
	rc, err := resolveRemote(rf)
	if err != nil {
		return err
	}

	// Redirect log output before the TUI takes the screen. Stray stderr
	// writes during Bubble Tea's alt-screen corrupt the visible buffer.
	restoreLog, _ := redirectLog()
	defer restoreLog()

	if rc != nil {
		// Remote mode: no local DB, no collector to probe, kill, or spawn —
		// every read/write goes over HTTP to the collector at rc.baseURL.
		st := store.NewRemote(rc.baseURL, rc.token)
		return tui.Run(ctx, st, lockGroup, view, tui.ServerModeRemote,
			tui.RemoteInfo{Enabled: true, SSHTarget: rc.sshTarget})
	}

	addr := fmt.Sprintf("%s:%d", paths.DefaultHost, paths.DefaultPort)

	srvMode := tui.ServerModeExisting
	alive, hasPTY := serverCapabilities(addr)
	if !alive || !hasPTY {
		srvMode = tui.ServerModeSpawned
		if alive && !hasPTY {
			// Stale server (built before PTY support): terminate it so we can
			// bind the port with the new binary.
			killStaleServer(addr)
		}
		// No running server (or just killed the stale one) — spawn a detached
		// one. Close/reopen the DB around the spawn so the child can acquire
		// the SQLite lock.
		d0, err := openDB()
		if err != nil {
			return err
		}
		_ = d0.Close()
		if err := spawnDetachedServer(addr); err != nil {
			// Non-fatal: fall through and let the TUI show an error if
			// the server is truly unavailable.
			fmt.Fprintf(os.Stderr, "warn: could not spawn detached server: %v\n", err)
		}
	}

	d, err := openDB()
	if err != nil {
		return err
	}
	defer d.Close()

	err = tui.Run(ctx, store.NewLocal(d), lockGroup, view, srvMode, tui.RemoteInfo{})
	if errors.Is(err, tui.ErrRestart) {
		// Bring the collector (and the claude PTYs it hosts) back from the
		// current binary. One that can re-exec itself (`ccdash server`, the
		// collector `ccdash web` runs — the portal comes back with it) does
		// so and resumes its sessions; anything else is stopped with its
		// sessions saved, and the re-exec'd ccdash spawns a fresh one.
		if !restartCollector(addr) {
			stopServer(addr)
		}
	}
	return err
}

// restartCollector asks the collector on addr to restart itself (POST
// /api/restart: it saves its hosted sessions, re-execs, and resumes them)
// and waits for it to answer again. false when it can't (an older
// collector, 404; one that can't re-exec, 501) or didn't come back — the
// caller then stops it the old way.
func restartCollector(addr string) bool {
	if !pingServer(addr) {
		return false
	}
	tok, err := loadToken()
	if err != nil {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/restart", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Ccdash-Token", tok)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		log.Printf("ccdash: %s/api/restart: %s; stopping it instead", addr, resp.Status)
		return false
	}
	// It goes away ~300 ms after answering, then re-execs and binds again.
	waitServerGone(addr, 5*time.Second)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if alive, hasPTY := serverCapabilities(addr); alive && hasPTY {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	log.Printf("ccdash: the collector on %s didn't come back within 20s after /api/restart", addr)
	return false
}

// restartIfAsked re-execs ccdash with the same arguments when the TUI
// returned tui.ErrRestart (settings → "Restart ccdash"); any other result
// passes through. runTUI's defers (DB close, log restore) have already run
// by the time this is called, and Exec keeps the PID and terminal.
func restartIfAsked(err error) error {
	if !errors.Is(err, tui.ErrRestart) {
		return err
	}
	return reexecSelf()
}

// reexecSelf replaces this process with the ccdash binary at its path,
// same arguments — the newly installed one after an update.
func reexecSelf() error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("restart: %w", err)
	}
	// Linux reports a replaced binary as "<path> (deleted)"; the new one
	// sits at <path>.
	self = strings.TrimSuffix(self, " (deleted)")
	if err := syscall.Exec(self, os.Args, os.Environ()); err != nil {
		return fmt.Errorf("restart: exec %s: %w", self, err)
	}
	return nil // unreachable: Exec only returns on failure
}

// stopServer asks the collector on addr to shut down and waits for the
// port to free. Only if it's still answering after that does it fall back
// to killStaleServer's PID-file SIGTERM — the PID file can be stale, so
// it isn't the first resort.
func stopServer(addr string) {
	if !pingServer(addr) {
		return
	}
	if tok, _ := loadToken(); tok != "" {
		// resume=1: the collector saves its hosted sessions so the fresh
		// one this restart spawns resumes them.
		req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/shutdown?resume=1", nil)
		if err == nil {
			req.Header.Set("X-Ccdash-Token", tok)
			if resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}
	if waitServerGone(addr, 3*time.Second) {
		return
	}
	killStaleServer(addr)
}

// spawnDetachedServer launches `ccdash server` as a session-leader child that
// outlives the current process. We poll healthz briefly so the TUI doesn't
// race against the child binding the port.
func spawnDetachedServer(addr string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(os.TempDir(), "ccdash-server.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(self, "server")
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Save PID so we can stop a server that stops answering later (the
	// server writes the same record itself once it starts).
	saveServerPID(cmd.Process.Pid, addr)
	// Detach: don't Wait. Release the child's process handle so the OS can
	// reap it on its own once it eventually exits.
	_ = cmd.Process.Release()

	// Wait up to ~3s for the new server to come up.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pingServer(addr) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("server didn't become ready within 3s (logs: %s)", logPath)
}

// redirectLog points the standard logger at $XDG_STATE_HOME/ccdash/ccdash.log
// (creating it if necessary) and returns a function that restores the
// original sink. We call this whenever we start a server in-process under a
// TUI so the alt-screen renderer doesn't get random log lines mixed into its
// output.
func redirectLog() (func(), error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		// Fall back to discarding logs entirely — better than corrupting TUI.
		prev := log.Default().Writer()
		log.SetOutput(io.Discard)
		return func() { log.SetOutput(prev) }, err
	}
	logPath := filepath.Join(stateDir, "ccdash.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		prev := log.Default().Writer()
		log.SetOutput(io.Discard)
		return func() { log.SetOutput(prev) }, err
	}
	prev := log.Default().Writer()
	log.SetOutput(f)
	return func() {
		log.SetOutput(prev)
		_ = f.Close()
	}, nil
}

// serverCapabilities probes the healthz endpoint and returns (alive, hasPTY).
// Old servers return plain "ok"; new servers return JSON {"ok":true,"pty":true}.
// When the body can't be parsed as JSON we assume the server is alive but
// lacks PTY support so the caller can kill and respawn it.
func serverCapabilities(addr string) (alive, hasPTY bool) {
	c := &http.Client{Timeout: 200 * time.Millisecond}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return true, false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	var caps struct {
		PTY bool `json:"pty"`
	}
	_ = json.Unmarshal(body, &caps)
	return true, caps.PTY
}

// pingServer returns true when an existing ccdash server already accepts
// requests on the address. We use a very short timeout because both endpoints
// are local; anything slower than ~200ms means the port isn't actually ours.
func pingServer(addr string) bool {
	alive, _ := serverCapabilities(addr)
	return alive
}

// killStaleServer stops the collector on addr: POST /shutdown first, and
// only if it still answers after that, SIGTERM to the process server.pid
// names — once signalServerPID has checked that process is that collector.
// Waits up to 2s for the port to free each time.
func killStaleServer(addr string) {
	tok, _ := loadToken()
	if tok != "" {
		req, err := http.NewRequestWithContext(context.Background(),
			http.MethodPost, "http://"+addr+"/shutdown", nil)
		if err == nil {
			req.Header.Set("X-Ccdash-Token", tok)
			resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}
	}
	if waitServerGone(addr, 2*time.Second) {
		return
	}
	if signalServerPID(addr) {
		waitServerGone(addr, 2*time.Second)
	}
}

// waitServerGone polls addr until nothing answers there (true) or d passes.
func waitServerGone(addr string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !pingServer(addr) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return !pingServer(addr)
}

func loadToken() (string, error) {
	p, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(p, "token"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func openDB() (*db.DB, error) {
	p, err := paths.DBPath()
	if err != nil {
		return nil, err
	}
	return db.Open(p)
}

func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		select {
		case <-ch:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func shorten(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len([]rune(s)) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

func humanTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return humanDuration(time.Since(t)) + " ago"
}

func humanDuration(d time.Duration) string {
	if d < time.Second {
		return "<1s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// helpers below kept here so we don't pull more dependencies just for printing.
var _ = json.Marshal
var _ = filepath.Base
