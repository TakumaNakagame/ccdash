package cli

// `ccdash restart`: schedule a collector restart for when no hosted claude
// is busy, see it or cancel it; --now restarts at once, after showing what
// that cuts off and a y typed at a terminal. The collector does the waiting (internal/server/restartwait.go), so this
// returns at once; -r drives a remote collector.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

func restartCmd(rf *remoteFlags) *cobra.Command {
	var cancel, status, now bool
	var timeout time.Duration
	c := &cobra.Command{
		Use:   "restart",
		Short: "Restart the collector once no hosted session is busy (resuming them all)",
		Long: `Schedules a restart of the running collector (` + "`ccdash server`" + `) for when no
session it hosts is working, holding an approval or a question, or waiting
on something in the background. It then stops every hosted claude and
resumes it with claude --resume — nothing is cut off mid-turn. ccdash (TUI,
portal, app) says so meanwhile, and the schedule gives up after --timeout.

--now doesn't wait: it lists the sessions it cuts off and asks first. Those
are resumed and told to check where they were and go on.

  ccdash restart            schedule it
  ccdash restart --status   show what it waits for
  ccdash restart --cancel   drop the schedule
  ccdash restart --now      restart now, after a y`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, closeFn, err := openStore(rf)
			if err != nil {
				return err
			}
			defer closeFn()
			ctx := cmd.Context()
			var rs model.RestartState
			switch {
			case now:
				return restartNow(ctx, st)
			case cancel:
				rs, err = st.CancelRestart(ctx)
			case status:
				rs, err = st.RestartStatus(ctx)
			default:
				rs, err = st.ScheduleRestart(ctx, "cli", timeout)
			}
			if err != nil {
				return fmt.Errorf("collector: %w (a scheduled restart needs a running `ccdash server` of v0.9.60 or later)", err)
			}
			printRestart(rs)
			return nil
		},
	}
	c.Flags().BoolVar(&cancel, "cancel", false, "cancel a scheduled restart")
	c.Flags().BoolVar(&status, "status", false, "show the scheduled restart")
	c.Flags().BoolVar(&now, "now", false, "restart at once, after showing what it cuts off")
	c.MarkFlagsMutuallyExclusive("now", "cancel", "status")
	c.Flags().DurationVar(&timeout, "timeout", 0, "give up after waiting this long (default 2h, max 24h)")
	return c
}

func printRestart(rs model.RestartState) {
	if !rs.Pending {
		switch rs.Last {
		case "cancelled":
			fmt.Println("no restart scheduled (the last one was cancelled)")
		case "expired":
			fmt.Println("no restart scheduled (the last one gave up waiting)")
		default:
			fmt.Println("no restart scheduled")
		}
		return
	}
	fmt.Printf("restart scheduled (since %s, gives up at %s)\n", rs.Since.Local().Format("15:04"), rs.Deadline.Local().Format("15:04"))
	fmt.Printf("  %d hosted session(s) will be stopped and resumed", rs.Hosted)
	if rs.Unregistered > 0 {
		fmt.Printf("; %d fresh claude(s) with no session yet will be dropped", rs.Unregistered)
	}
	fmt.Println()
	if len(rs.Waiting) == 0 {
		fmt.Println("  nothing busy — restarting in a moment")
		return
	}
	fmt.Println("  waiting for:")
	printRestartRows(rs.Waiting)
}

func printRestartRows(rows []model.RestartBlocker) {
	for _, b := range rows {
		ref := shortID(b.SessionID)
		if b.Num > 0 {
			ref = fmt.Sprintf("#%d", b.Num)
		}
		fmt.Printf("    %-6s %s  %s\n", ref, b.Why, shorten(b.Title, 50))
	}
}

// restartNow asks at a terminal: cutting sessions off is a person's
// decision, so a script — or a claude running this command — can't.
func restartNow(ctx context.Context, st store.Store) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("--now asks for a y at a terminal; use `ccdash restart` to wait until nothing is busy")
	}
	rs, err := st.RestartStatus(ctx)
	if err != nil {
		return fmt.Errorf("collector: %w", err)
	}
	var work, ask []model.RestartBlocker
	for _, b := range rs.Busy {
		if b.Kind == model.RestartKindAsk {
			ask = append(ask, b)
		} else {
			work = append(work, b)
		}
	}
	fmt.Printf("%d hosted session(s) will be stopped and resumed.\n", rs.Hosted)
	if len(work) > 0 {
		fmt.Printf("Cut off mid-work, then told to go on (%d):\n", len(work))
		printRestartRows(work)
	}
	if len(ask) > 0 {
		fmt.Printf("Lose the question they show you (%d):\n", len(ask))
		printRestartRows(ask)
	}
	fmt.Print("Restart now? [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		fmt.Println("nothing done")
		return nil
	}
	if err := st.RestartNow(ctx); err != nil {
		return fmt.Errorf("collector: %w", err)
	}
	fmt.Println("restarting")
	return nil
}
