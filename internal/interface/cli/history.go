package cli

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

type historyTableView struct {
	Name     string `json:"name"`
	Inserted int    `json:"inserted"`
	Updated  int    `json:"updated"`
	Deleted  int    `json:"deleted"`
}

type historyTxView struct {
	GTID      string             `json:"gtid"`
	Time      string             `json:"time"`
	SQL       string             `json:"sql"`
	Truncated bool               `json:"truncated"`
	Tables    []historyTableView `json:"tables"`
	Inserted  int                `json:"inserted"`
	Updated   int                `json:"updated"`
	Deleted   int                `json:"deleted"`
	DDL       bool               `json:"ddl"`
	File      string             `json:"file"`
}

type historyEventsView struct {
	Line       int             `json:"line"`
	Recorded   bool            `json:"recorded"`
	Items      []historyTxView `json:"items"`
	NextBefore *string         `json:"next_before"`
	Retention  string          `json:"retention"`
	FromTx     string          `json:"from_tx,omitempty"`
}

type historyRestorePreview struct {
	DryRun   bool   `json:"dry_run"`
	Line     int    `json:"line"`
	Base     string `json:"base"`
	BaseGTID string `json:"base_gtid,omitempty"`
	Replay   int    `json:"replay"`
	GTID     string `json:"gtid"`
	Time     string `json:"time"`
	SQL      string `json:"sql,omitempty"`
}

type historyStatusView struct {
	Capabilities []string `json:"capabilities"`
}

// checkHistoryDryRun verifies the history module on the branch's node
// advertises "restore_dry_run" before sending dry_run: true, because older
// history releases ignore unknown JSON fields and would execute a real restore.
func checkHistoryDryRun(ctx context.Context, c Client, n domain.Name) error {
	var br struct {
		Node string `json:"node"`
	}
	if err := c.Do(ctx, "GET", "/v1/branches/"+n.String(), nil, &br); err != nil {
		return fmt.Errorf("this history module dry-run check failed reading branch %s: %w; restore was not started", n, err)
	}
	statusPath := "/v1/ext/history/status"
	if br.Node != "" {
		statusPath += "?node=" + url.QueryEscape(br.Node)
	}
	var st historyStatusView
	if err := c.Do(ctx, "GET", statusPath, nil, &st); err != nil {
		return fmt.Errorf("this history module does not support restore preview (status check failed: %w); update the history module", err)
	}
	if !slices.Contains(st.Capabilities, "restore_dry_run") {
		return fmt.Errorf("this history module does not support restore preview; update the history module")
	}
	return nil
}

func historyRowsLabel(tx historyTxView) string {
	if tx.DDL && tx.Inserted+tx.Updated+tx.Deleted == 0 {
		return "schema"
	}
	var parts []string
	if tx.Inserted > 0 {
		parts = append(parts, fmt.Sprintf("+%d", tx.Inserted))
	}
	if tx.Updated > 0 {
		parts = append(parts, fmt.Sprintf("~%d", tx.Updated))
	}
	if tx.Deleted > 0 {
		parts = append(parts, fmt.Sprintf("-%d", tx.Deleted))
	}
	if len(parts) == 0 {
		return "no rows"
	}
	return strings.Join(parts, " ")
}

func historyTablesLabel(tables []historyTableView) string {
	if len(tables) == 0 {
		return "-"
	}
	names := make([]string, len(tables))
	for i, tb := range tables {
		names[i] = tb.Name
	}
	return strings.Join(names, ",")
}

func historyShortSQL(sql string) string {
	one := strings.Join(strings.Fields(sql), " ")
	if len([]rune(one)) > 80 {
		return string([]rune(one)[:79]) + "…"
	}
	return one
}

func (a *App) historyCommand() *cobra.Command {
	var (
		line      int
		limit     int
		before    string
		inherited bool
	)
	cmd := &cobra.Command{
		Use:   "history <branch>",
		Short: "List recorded transactions of a branch (requires the history module)",
		Args:  cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			if limit < 1 || limit > 500 {
				return fmt.Errorf("--limit must be from 1 to 500")
			}
			if cmd.Flags().Changed("line") && line < 0 {
				return fmt.Errorf("--line must be >= 0")
			}
			q := url.Values{}
			q.Set("limit", fmt.Sprintf("%d", limit))
			if cmd.Flags().Changed("line") {
				q.Set("line", fmt.Sprintf("%d", line))
			}
			if before != "" {
				q.Set("before", before)
			}
			if inherited {
				q.Set("own", "false")
			}
			var out historyEventsView
			path := "/v1/ext/history/branches/" + n.String() + "/events?" + q.Encode()
			if err := c.Do(cmd.Context(), "GET", path, nil, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(out)
			}
			if !out.Recorded {
				fmt.Fprintf(a.Stdout, "Branch %s is not recorded.\n", n)
				return nil
			}
			if len(out.Items) == 0 {
				fmt.Fprintf(a.Stdout, "No recorded transactions on line %d of %s.\n", out.Line, n)
				return nil
			}
			tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "GTID\tTIME\tROWS\tTABLES\tSTATEMENT")
			for _, tx := range out.Items {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					tx.GTID, localTime(tx.Time), historyRowsLabel(tx), historyTablesLabel(tx.Tables), historyShortSQL(tx.SQL))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if out.NextBefore != nil && *out.NextBefore != "" {
				fmt.Fprintf(a.Stderr, "More available: db-branch branch history %s --line %d --before %s\n", n, out.Line, *out.NextBefore)
			}
			return nil
		}),
	}
	cmd.Flags().IntVar(&line, "line", 0, "history line number (default: live line)")
	cmd.Flags().IntVar(&limit, "limit", 100, "maximum transactions to return (1..500)")
	cmd.Flags().StringVar(&before, "before", "", "GTID cursor from a previous page (next_before)")
	cmd.Flags().BoolVar(&inherited, "inherited", false, "include transactions inherited from the checkpoint the line was restored from")
	return cmd
}

func (a *App) printHistoryPreview(label, branch string, preview historyRestorePreview) error {
	if a.output == "json" {
		return a.printJSON(preview)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(a.Stdout, "Dry run (nothing was changed):")
	fmt.Fprintf(tw, "  %s:\t%s (line %d)\n", label, branch, preview.Line)
	fmt.Fprintf(tw, "  Base:\t%s\n", preview.Base)
	fmt.Fprintf(tw, "  Target:\t%s (%s)\n", preview.GTID, localTime(preview.Time))
	fmt.Fprintf(tw, "  Replay:\t%d transaction(s)\n", preview.Replay)
	if preview.SQL != "" {
		fmt.Fprintf(tw, "  Statement:\t%s\n", historyShortSQL(preview.SQL))
	}
	return tw.Flush()
}

type restoreHistoryOpts struct {
	gtid    string
	timeStr string
	line    int
	dryRun  bool
	noWait  *bool
}

func (a *App) restoreCommand(noWait *bool) *cobra.Command {
	opts := &restoreHistoryOpts{noWait: noWait}
	cmd := &cobra.Command{
		Use:   "restore <branch> [<checkpoint>]",
		Short: "Put a branch back to a checkpoint, or to a recorded GTID or time (changes after the point are lost: save a checkpoint first)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: a.restoreRun(opts),
	}
	cmd.Flags().StringVar(&opts.gtid, "gtid", "", "recorded transaction GTID to restore to (requires the history module)")
	cmd.Flags().StringVar(&opts.timeStr, "time", "", "RFC 3339 timestamp to restore to, e.g. 2026-11-12T15:30:00Z (requires the history module)")
	cmd.Flags().IntVar(&opts.line, "line", 0, "history line number for --gtid or --time (default: live line)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "preview the checkpoint and transaction replay count without changing the branch (for --gtid or --time)")
	return cmd
}

func (a *App) restoreRun(opts *restoreHistoryOpts) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		gtidChanged := cmd.Flags().Changed("gtid")
		timeChanged := cmd.Flags().Changed("time")
		if gtidChanged && opts.gtid == "" {
			return fmt.Errorf("--gtid cannot be empty")
		}
		if timeChanged && opts.timeStr == "" {
			return fmt.Errorf("--time cannot be empty")
		}
		hasGTID := gtidChanged && opts.gtid != ""
		hasTime := timeChanged && opts.timeStr != ""
		if hasGTID && hasTime {
			return fmt.Errorf("specify either --gtid or --time, not both")
		}
		if !hasGTID && !hasTime {
			if len(args) != 2 {
				return fmt.Errorf("give <checkpoint>, or specify --gtid or --time")
			}
			if opts.dryRun || cmd.Flags().Changed("line") {
				return fmt.Errorf("--dry-run and --line apply only with --gtid or --time")
			}
			return a.restoreCheckpoint(opts.noWait)(cmd, args)
		}
		if len(args) != 1 {
			return fmt.Errorf("cannot specify both <checkpoint> and --gtid/--time")
		}
		if cmd.Flags().Changed("line") && opts.line < 0 {
			return fmt.Errorf("--line must be >= 0")
		}
		if hasTime {
			if _, err := time.Parse(time.RFC3339, opts.timeStr); err != nil {
				return fmt.Errorf("--time: must be RFC 3339, e.g. 2026-11-12T15:30:00Z (%w)", err)
			}
		}
		return a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			body := map[string]any{}
			if hasGTID {
				body["gtid"] = opts.gtid
			} else {
				body["time"] = opts.timeStr
			}
			if cmd.Flags().Changed("line") {
				body["line"] = opts.line
			}
			path := "/v1/ext/history/branches/" + n.String() + "/restore"
			if opts.dryRun {
				if err := checkHistoryDryRun(cmd.Context(), c, n); err != nil {
					return err
				}
				body["dry_run"] = true
				var preview historyRestorePreview
				if err := c.Do(cmd.Context(), "POST", path, body, &preview); err != nil {
					return err
				}
				return a.printHistoryPreview("Branch", n.String(), preview)
			}
			fmt.Fprintf(a.Stderr, "The current state of %s is replaced and is not saved. To keep it, save a checkpoint first: db-branch branch checkpoint %s\n", n, n)
			if err := a.start(cmd.Context(), c, "POST", path, body, *opts.noWait); err != nil || *opts.noWait {
				return err
			}
			fmt.Fprintf(a.Stdout, "Restored %s.\n", n)
			return nil
		})(cmd, args)
	}
}
