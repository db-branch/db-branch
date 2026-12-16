package cli

import (
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

type usageQueryOpts struct {
	by         string
	sortBy     string
	userFilter string
	teamFilter string
	asc        bool
	staleDays  int
}

func (o usageQueryOpts) requestPath() string {
	q := url.Values{}
	for _, kv := range [][2]string{
		{"by", o.by},
		{"sort", o.sortBy},
		{"user", o.userFilter},
		{"team", o.teamFilter},
	} {
		if kv[1] != "" {
			q.Set(kv[0], kv[1])
		}
	}
	if o.asc {
		q.Set("order", "asc")
	}
	if o.staleDays > 0 {
		q.Set("stale_days", strconv.Itoa(o.staleDays))
	}
	if enc := q.Encode(); enc != "" {
		return "/v1/usage?" + enc
	}
	return "/v1/usage"
}

func (a *App) usageCommand() *cobra.Command {
	var opts usageQueryOpts
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show disk usage and quota status by branch, user, team, and base",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			var rep domain.UsageReport
			if err := c.Do(cmd.Context(), "GET", opts.requestPath(), nil, &rep); err != nil {
				return err
			}
			if asJSON || a.output == "json" {
				return a.printJSON(rep)
			}
			return a.printUsageReport(rep, opts.by)
		},
	}
	cmd.Flags().StringVar(&opts.by, "by", "all", "group to display: branch, user, team, base, or all")
	cmd.Flags().StringVar(&opts.sortBy, "sort", "size", "sort field: size, accessed, created, or name")
	cmd.Flags().BoolVar(&opts.asc, "asc", false, "sort in ascending order")
	cmd.Flags().IntVar(&opts.staleDays, "stale-days", 7, "idle days threshold for cleanup candidates")
	cmd.Flags().StringVar(&opts.userFilter, "user", "", "filter by user ID or name")
	cmd.Flags().StringVar(&opts.teamFilter, "team", "", "filter by team name")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print raw JSON output")
	return cmd
}

func (a *App) printUsageReport(rep domain.UsageReport, by string) error {
	mode := strings.ToLower(strings.TrimSpace(by))
	if mode == "" {
		mode = "all"
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	sections := []struct {
		match  string
		show   bool
		render func()
	}{
		{"branch", true, func() { writeBranchUsageTable(tw, rep.Branches) }},
		{"user", true, func() { writeUserUsageTable(tw, rep.Users) }},
		{"team", true, func() { writeTeamUsageTable(tw, rep.Teams) }},
		{"base", len(rep.Bases) > 0, func() { writeBaseUsageTable(tw, rep.Bases) }},
	}
	wrote := false
	for _, sec := range sections {
		if (mode != "all" && mode != sec.match) || !sec.show {
			continue
		}
		if wrote {
			fmt.Fprintln(tw)
		}
		sec.render()
		wrote = true
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	writeUsageWarnings(a.Stdout, rep.Warnings)
	return nil
}

func writeUsageWarnings(w io.Writer, warnings []domain.QuotaWarning) {
	if len(warnings) == 0 {
		return
	}
	fmt.Fprintln(w, "\nWarnings:")
	for _, warn := range warnings {
		fmt.Fprintf(w, "  - [%s] %s %s: %s / %s (%.1f%%)\n",
			warn.Status, warn.Scope, warn.Subject, HumanBytes(warn.UsedBytes), HumanBytes(warn.LimitBytes), warn.UsagePercent)
	}
}

func formatLimitPct(limit uint64, pct float64) (string, string) {
	if limit == 0 {
		return "-", "-"
	}
	return HumanBytes(limit), fmt.Sprintf("%.1f%%", pct)
}

func writeBranchUsageTable(tw *tabwriter.Writer, items []domain.BranchDiskUsage) {
	fmt.Fprintln(tw, "BRANCH\tOWNER\tTEAM\tWRITTEN\tSNAPSHOTS\tTOTAL\tLIMIT\tUSAGE\tSTATUS\tLAST ACCESSED")
	for _, b := range items {
		owner := b.OwnerName
		if owner == "" {
			owner = b.Owner
		}
		team := b.Team
		if team == "" {
			team = "-"
		}
		lim, pct := formatLimitPct(b.LimitBytes, b.UsagePercent)
		acc := "-"
		if !b.LastAccessedAt.IsZero() {
			acc = b.LastAccessedAt.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			b.Name, orDash(&owner), team, HumanBytes(b.WrittenBytes), HumanBytes(b.SnapshotsBytes),
			HumanBytes(b.TotalBytes), lim, pct, b.Status, acc)
	}
}

func writeUserUsageTable(tw *tabwriter.Writer, items []domain.UserDiskUsage) {
	fmt.Fprintln(tw, "USER\tTEAM\tBRANCHES\tWRITTEN\tSNAPSHOTS\tTOTAL\tLIMIT\tUSAGE\tSTATUS")
	for _, u := range items {
		name := u.DisplayName
		if name == "" {
			name = u.User
		}
		team := u.Team
		if team == "" {
			team = "-"
		}
		lim, pct := formatLimitPct(u.LimitBytes, u.UsagePercent)
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			name, team, u.BranchCount, HumanBytes(u.WrittenBytes), HumanBytes(u.SnapshotsBytes),
			HumanBytes(u.TotalBytes), lim, pct, u.Status)
	}
}

func writeTeamUsageTable(tw *tabwriter.Writer, items []domain.TeamDiskUsage) {
	fmt.Fprintln(tw, "TEAM\tBRANCHES\tWRITTEN\tSNAPSHOTS\tTOTAL\tLIMIT\tUSAGE\tSTATUS")
	for _, tm := range items {
		lim, pct := formatLimitPct(tm.LimitBytes, tm.UsagePercent)
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			tm.Team, tm.BranchCount, HumanBytes(tm.WrittenBytes), HumanBytes(tm.SnapshotsBytes),
			HumanBytes(tm.TotalBytes), lim, pct, tm.Status)
	}
}

func writeBaseUsageTable(tw *tabwriter.Writer, items []domain.BaseDiskUsage) {
	fmt.Fprintln(tw, "BASE\tNODES\tWRITTEN\tSNAPSHOTS\tTOTAL")
	for _, b := range items {
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n",
			b.Name, b.NodeCount, HumanBytes(b.WrittenBytes), HumanBytes(b.SnapshotsBytes), HumanBytes(b.TotalBytes))
	}
}
