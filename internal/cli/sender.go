package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// senderCmd manages outside senders (docs/decisions/0013-external-senders.md):
// programs that type into this machine's hosted sessions as the operator.
// It opens the local DB on purpose: a sender and its token are made only
// by a person on this machine — never through the hub, remote mode or MCP.
func senderCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "sender",
		Short: "Manage outside senders (programs that type into sessions as you)",
		Long: `An outside sender is a program you trust to relay what YOU wrote somewhere
else (a chat room, a decision card) into a session here. It must confirm that
you wrote it before sending: ccdash types the text as your own input, with no
header, so a "go ahead" from it counts as yours. ccdash still never types onto
an approval, a dialog or a busy session, and never runs a slash command.

The portal, the app and the TUI mark what a sender typed with its label and
colour. Its token opens only /ext/sessions and /ext/sessions/{id}/input on
this machine's collector (docs/decisions/0013-external-senders.md).

  ccdash sender                                   # list
  ccdash sender add poco --label ポコ --color '#f97316'
  ccdash sender rotate poco                       # new token; the old one stops
  ccdash sender set poco --label ポコ --color '#22c55e'
  ccdash sender remove poco

The token is printed once, by add and rotate. Run it on the machine whose
collector the sender talks to (it opens the local DB).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return listSenders(cmd) },
	}
	var label, color string
	add := &cobra.Command{
		Use:   "add <name>",
		Short: "Register a sender and print its token (once)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !model.ValidSenderName(name) {
				return fmt.Errorf("name: a short lower-case word (a-z 0-9 - _, at most 32)")
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			ctx := cmd.Context()
			if label == "" {
				label = name
			}
			if !model.ValidSenderLabel(label) {
				return fmt.Errorf("label: one line of at most 24 characters")
			}
			if color == "" {
				ss, err := d.ListSenders(ctx)
				if err != nil {
					return err
				}
				var used []string
				for _, s := range ss {
					used = append(used, s.Color)
				}
				color = model.PickColor(used, "")
			}
			if !model.ValidColor(color) {
				return fmt.Errorf("color: #rrggbb")
			}
			tok, hash, err := auth.NewSenderToken()
			if err != nil {
				return err
			}
			if err := d.AddSender(ctx, model.Sender{Name: name, Label: label, Color: color}, hash); err != nil {
				if strings.Contains(err.Error(), "UNIQUE") {
					return fmt.Errorf("a sender named %q exists (rotate its token, or remove it first)", name)
				}
				return err
			}
			printToken(name, tok)
			return nil
		},
	}
	add.Flags().StringVar(&label, "label", "", "what the screens show (default: the name)")
	add.Flags().StringVar(&color, "color", "", "#rrggbb (default: one far from the other senders')")

	rotate := &cobra.Command{
		Use:   "rotate <name>",
		Short: "Make a new token for a sender (the old one stops working)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			tok, hash, err := auth.NewSenderToken()
			if err != nil {
				return err
			}
			if err := senderErr(d.RotateSender(cmd.Context(), args[0], hash), args[0]); err != nil {
				return err
			}
			printToken(args[0], tok)
			return nil
		},
	}
	var setLabel, setColor string
	set := &cobra.Command{
		Use:   "set <name>",
		Short: "Change a sender's label and / or colour",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if setLabel == "" && setColor == "" {
				return fmt.Errorf("give --label and / or --color")
			}
			if setLabel != "" && !model.ValidSenderLabel(setLabel) {
				return fmt.Errorf("label: one line of at most 24 characters")
			}
			if setColor != "" && !model.ValidColor(setColor) {
				return fmt.Errorf("color: #rrggbb")
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			if err := senderErr(d.SetSenderLook(cmd.Context(), args[0], setLabel, setColor), args[0]); err != nil {
				return err
			}
			return listSenders(cmd)
		},
	}
	set.Flags().StringVar(&setLabel, "label", "", "what the screens show")
	set.Flags().StringVar(&setColor, "color", "", "#rrggbb")
	remove := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a sender; its token stops working at once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			if err := senderErr(d.RemoveSender(cmd.Context(), args[0]), args[0]); err != nil {
				return err
			}
			fmt.Printf("removed %s (what it typed stays marked)\n", args[0])
			return nil
		},
	}
	c.AddCommand(add, rotate, set, remove)
	return c
}

func senderErr(err error, name string) error {
	if errors.Is(err, db.ErrNoSender) {
		return fmt.Errorf("no sender named %q (ccdash sender lists them)", name)
	}
	return err
}

func listSenders(cmd *cobra.Command) error {
	d, err := openDB()
	if err != nil {
		return err
	}
	defer d.Close()
	ss, err := d.ListSenders(cmd.Context())
	if err != nil {
		return err
	}
	if len(ss) == 0 {
		fmt.Println("(no senders; ccdash sender add <name> registers one)")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tLABEL\tCOLOR\tADDED\tLAST USED")
	for _, s := range ss {
		used := "-"
		if !s.LastUsedAt.IsZero() {
			used = s.LastUsedAt.Local().Format(time.DateTime)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Name, s.Label, s.Color, s.CreatedAt.Local().Format(time.DateOnly), used)
	}
	return tw.Flush()
}

// printToken shows a new token once: the token alone on stdout (so it can
// be piped into a secret store), the advice on stderr.
func printToken(name, tok string) {
	fmt.Fprintf(os.Stderr, "token for %s (shown once; keep it in a secret store, mode 0600):\n", name)
	fmt.Println(tok)
	fmt.Fprintf(os.Stderr, "send with: Authorization: Bearer <token> to http://127.0.0.1:<port>/ext/sessions/{ref}/input\n")
}
