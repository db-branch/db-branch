package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

type branchView struct {
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Reason   *string `json:"status_reason"`
	Base           string  `json:"base"`
	Snapshot       string  `json:"snapshot"`
	ParentBranch   *string `json:"parent_branch,omitempty"`
	ParentSnapshot *string `json:"parent_snapshot,omitempty"`
	Runtime        string  `json:"runtime"`
	// BaseRuntime is the base's; it differs once the branch is upgraded.
	BaseRuntime string  `json:"base_runtime"`
	Node        string  `json:"node"`
	CreatedAt   string  `json:"created_at"`
	ExpiresAt   *string `json:"expires_at"`
	ResetAt     *string `json:"reset_at"`
	Owner       *string `json:"owner"`
	OwnerName   *string `json:"owner_name,omitempty"`
	ID          string  `json:"id"`
	Access          string  `json:"access"`
	Record          bool    `json:"record"`
	StatsUpdating   bool    `json:"stats_updating"`
	StatsWarning    *string `json:"stats_warning"`
	IdlePause       *string `json:"idle_pause,omitempty"`
	PausedReason    *string `json:"paused_reason,omitempty"`
	LastConnectedAt *string `json:"last_connected_at,omitempty"`
	Connection      struct {
		Host string `json:"host"`
		Port int    `json:"port"`
		User string `json:"user"`
	} `json:"connection"`
	Proxy *struct {
		Host string `json:"host"`
		Port int    `json:"port"`
		User string `json:"user"`
	} `json:"proxy"`
	Storage *struct {
		Used       uint64 `json:"used"`
		Referenced uint64 `json:"referenced"`
	} `json:"storage"`
}

func orDash(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}

// HumanBytes formats a byte count with binary units.
func HumanBytes(n uint64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	v, i := float64(n)/1024, 0
	for v >= 1024 && i < len(units)-1 {
		v, i = v/1024, i+1
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func (a *App) printJSON(v any) error {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// named runs f with a validated name argument and a client. "owner/name",
// as lists show branches, means name.
func (a *App) named(f func(cmd *cobra.Command, c Client, n domain.Name) error) func(*cobra.Command, []string) error {
	return a.parseNamed(true, f)
}

// exactNamed runs f with a validated name argument without stripping an
// "owner/" prefix, for resources such as bases that have no owner namespace.
func (a *App) exactNamed(f func(cmd *cobra.Command, c Client, n domain.Name) error) func(*cobra.Command, []string) error {
	return a.parseNamed(false, f)
}

func (a *App) parseNamed(stripOwner bool, f func(cmd *cobra.Command, c Client, n domain.Name) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		arg := args[0]
		if stripOwner {
			if i := strings.LastIndex(arg, "/"); i >= 0 {
				arg = arg[i+1:]
			}
		}
		n, err := domain.ParseName(arg)
		if err != nil {
			return err
		}
		c, err := a.client()
		if err != nil {
			return err
		}
		return f(cmd, c, n)
	}
}

func (a *App) branchCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "branch", Aliases: []string{"br"}, Short: "Create, reset, pause and delete branches"}
	var noWait bool

	create := a.branchCreateCommand(&noWait)
	fork := a.branchForkCommand(&noWait)
	list := a.branchListCommand()
	show := &cobra.Command{
		Use: "show <name>", Short: "Show a branch", Args: cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error { return a.showBranch(cmd, c, n) }),
	}
	dsn := a.branchDSNCommand()
	reset := a.branchActionCommand("reset <name>", "Discard every change since the branch was created", "POST", "/reset", &noWait)
	pause := a.branchActionCommand("pause <name>", "Stop the branch's database server, keeping its data (no memory is held; resume starts it again)", "POST", "/pause", &noWait)
	resume := a.branchActionCommand("resume <name>", "Start a paused branch's database server again (same port and credentials)", "POST", "/resume", &noWait)
	recreate := a.branchRecreateCommand(&noWait)
	del := a.branchActionCommand("delete <name>", "Delete a branch", "DELETE", "", &noWait, "rm")
	extend := a.branchExtendCommand()
	restore := a.restoreCommand(&noWait)
	for _, c := range []*cobra.Command{create, fork, reset, pause, resume, recreate, del, restore} {
		c.Flags().BoolVar(&noWait, "no-wait", false, "print the operation ID and return immediately")
	}
	upgrade := a.upgradeCommand(&noWait)
	upgrade.Flags().BoolVar(&noWait, "no-wait", false, "print the operation ID and return immediately")
	merge := a.mergeCommand(&noWait)
	cmd.AddCommand(create, fork, list, show, dsn, reset, pause, resume, recreate, del, extend, a.branchAutoPauseCommand(), a.checkpointCommand(), a.checkpointsCommand(), a.historyCommand(), restore, upgrade, merge, a.branchConfigCommand())
	return cmd
}

type branchCreateOpts struct {
	base      string
	snapshot  string
	initSQL   string
	initFile  string
	ttl       string
	node      string
	owner     string
	access    string
	record    bool
	idlePause string
	runtime   string
}

func (a *App) branchCreateCommand(noWait *bool) *cobra.Command {
	var o branchCreateOpts
	cmd := &cobra.Command{
		Use:   "create <name> --base <base>",
		Short: "Clone a base into a new branch",
		Args:  cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			return a.runBranchCreate(cmd, c, n, o, *noWait)
		}),
	}
	cmd.Flags().StringVar(&o.base, "base", "", "base to clone (required)")
	cmd.Flags().StringVar(&o.snapshot, "snapshot", "", "base snapshot (default: latest)")
	cmd.Flags().StringVar(&o.initSQL, "init-sql", "", "SQL to run once after cloning (e.g. masking)")
	cmd.Flags().StringVar(&o.initFile, "init-file", "", "read --init-sql from a file")
	cmd.Flags().StringVar(&o.ttl, "ttl", "", "delete automatically after this long, e.g. 72h")
	cmd.Flags().StringVar(&o.node, "node", "", "cluster node to create it on (default: chosen by load)")
	cmd.Flags().StringVar(&o.owner, "owner", "", "who manages the branch (admins only; default: you)")
	cmd.Flags().BoolVar(&o.record, "record", false, "record the branch's changes so it can be restored to any point (needs the history module); decided now, it cannot be turned on or off later")
	cmd.Flags().StringVar(&o.runtime, "runtime", "", "create the branch, then upgrade it to this newer runtime of the base's engine (engine@version), e.g. mysql@8.4.13: an old/new pair from one base")
	cmd.Flags().StringVar(&o.idlePause, "idle-pause", "", "auto-pause after idle duration (e.g. 30m, off, or inherit)")
	cmd.Flags().StringVar(&o.access, "access", "", "private (own password, owner and admins only) or open (anyone, shared password)")
	return cmd
}

func (a *App) runBranchCreate(cmd *cobra.Command, c Client, n domain.Name, o branchCreateOpts, noWait bool) error {
	if _, err := domain.ParseName(o.base); err != nil {
		return fmt.Errorf("--base: %w", err)
	}
	if err := validateAccessFlag(o.access); err != nil {
		return err
	}
	if cmd.Flags().Changed("idle-pause") {
		if _, err := domain.ParseIdlePause(o.idlePause); err != nil {
			return err
		}
	}
	sql, err := readOptionalInitSQL(o.initSQL, o.initFile)
	if err != nil {
		return err
	}
	body := map[string]any{"name": n.String(), "base": o.base, "init_sql": sql, "ttl": o.ttl}
	setOptionalString(body, "snapshot", o.snapshot)
	setOptionalString(body, "node", o.node)
	setOptionalString(body, "owner", o.owner)
	setOptionalString(body, "access", o.access)
	if o.record {
		body["record"] = true
	}
	if cmd.Flags().Changed("idle-pause") {
		setOptionalString(body, "idle_pause", o.idlePause)
	}
	if o.runtime != "" {
		if _, err := parseRuntimeArg(o.runtime); err != nil {
			return fmt.Errorf("--runtime: %w", err)
		}
		body["runtime"] = o.runtime
		return a.createUpgraded(cmd, c, n, body, noWait)
	}
	if err := a.start(cmd.Context(), c, "POST", "/v1/branches", body, noWait); err != nil || noWait {
		return err
	}
	return a.showBranch(cmd, c, n)
}

type branchForkOpts struct {
	checkpoint string
	clean      bool
	initSQL    string
	initFile   string
	ttl        string
	node       string
	owner      string
	access     string
	record     bool
	idlePause  string
	at         string
	gtid       string
	before     bool
	after      bool
	line       int
	dryRun     bool
}

func (a *App) branchForkCommand(noWait *bool) *cobra.Command {
	var o branchForkOpts
	cmd := &cobra.Command{
		Use:   "fork <source-branch> [<new-name>]",
		Short: "Fork an existing branch (current state, checkpoint, or recorded time/GTID) into a new independent branch",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runBranchFork(cmd, args, o, *noWait)
		},
	}
	cmd.Flags().StringVar(&o.checkpoint, "checkpoint", "", "parent checkpoint name (or @reset) to fork from (default: current live state)")
	cmd.Flags().StringVar(&o.at, "at", "", "RFC 3339 timestamp to fork at, e.g. 2026-11-12T15:30:00Z (requires the history module)")
	cmd.Flags().StringVar(&o.gtid, "gtid", "", "recorded transaction GTID (uuid:n) to fork at (requires the history module)")
	cmd.Flags().BoolVar(&o.before, "before", false, "with --gtid, fork to the state just before that transaction")
	cmd.Flags().BoolVar(&o.after, "after", false, "with --gtid, fork to the state just after that transaction (default)")
	cmd.Flags().IntVar(&o.line, "line", 0, "history line number for --at or --gtid (default: live line)")
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "preview the checkpoint and transaction replay count without creating a branch (for --at or --gtid)")
	cmd.Flags().BoolVar(&o.clean, "clean", false, "stop a ready parent cleanly before taking the snapshot (ignored with --checkpoint, --at/--gtid, or paused parent)")
	cmd.Flags().StringVar(&o.initSQL, "init-sql", "", "SQL to run once on the child after cloning")
	cmd.Flags().StringVar(&o.initFile, "init-file", "", "read --init-sql from a file")
	cmd.Flags().StringVar(&o.ttl, "ttl", "", "delete automatically after this long, e.g. 24h")
	cmd.Flags().StringVar(&o.node, "node", "", "cluster node (must match the parent's node)")
	cmd.Flags().StringVar(&o.owner, "owner", "", "who manages the branch (admins only; default: you)")
	cmd.Flags().StringVar(&o.access, "access", "", "private (own password, owner and admins only) or open (anyone, shared password)")
	cmd.Flags().BoolVar(&o.record, "record", false, "record the forked branch's changes (needs the history module)")
	cmd.Flags().StringVar(&o.idlePause, "idle-pause", "", "auto-pause after idle duration (e.g. 30m, off, or inherit)")
	return cmd
}

func validateForkAtTarget(cmd *cobra.Command, o branchForkOpts) (bool, error) {
	if cmd.Flags().Changed("at") && o.at == "" {
		return false, fmt.Errorf("--at cannot be empty")
	}
	if cmd.Flags().Changed("gtid") && o.gtid == "" {
		return false, fmt.Errorf("--gtid cannot be empty")
	}
	if o.at != "" && o.gtid != "" {
		return false, fmt.Errorf("specify either --at or --gtid, not both")
	}
	if o.at != "" {
		if _, err := time.Parse(time.RFC3339, o.at); err != nil {
			return false, fmt.Errorf("--at: must be RFC 3339, e.g. 2026-11-12T15:30:00Z (%w)", err)
		}
		return true, nil
	}
	return o.gtid != "", nil
}

func validateForkAtFlags(cmd *cobra.Command, o branchForkOpts) (bool, error) {
	isForkAt, err := validateForkAtTarget(cmd, o)
	if err != nil {
		return false, err
	}
	if isForkAt && cmd.Flags().Changed("checkpoint") {
		return false, fmt.Errorf("--checkpoint cannot be combined with --at or --gtid")
	}
	if o.before && o.after {
		return false, fmt.Errorf("specify either --before or --after, not both")
	}
	if (o.before || o.after) && o.gtid == "" {
		return false, fmt.Errorf("--before and --after apply only with --gtid")
	}
	if (o.dryRun || cmd.Flags().Changed("line")) && !isForkAt {
		return false, fmt.Errorf("--dry-run and --line apply only with --at or --gtid")
	}
	if cmd.Flags().Changed("line") && o.line < 0 {
		return false, fmt.Errorf("--line must be >= 0")
	}
	return isForkAt, nil
}

func buildForkRequestBody(cmd *cobra.Command, dst domain.Name, hasName bool, o branchForkOpts, sql string, isForkAt bool) map[string]any {
	body := map[string]any{}
	if hasName {
		body["name"] = dst.String()
	}
	setOptionalString(body, "checkpoint", o.checkpoint)
	setOptionalString(body, "at", o.at)
	setOptionalString(body, "gtid", o.gtid)
	if o.before {
		body["before"] = true
	}
	if isForkAt && cmd.Flags().Changed("line") {
		body["line"] = o.line
	}
	if o.clean {
		body["clean"] = true
	}
	setOptionalString(body, "init_sql", sql)
	setOptionalString(body, "ttl", o.ttl)
	setOptionalString(body, "node", o.node)
	setOptionalString(body, "owner", o.owner)
	setOptionalString(body, "access", o.access)
	if o.record {
		body["record"] = true
	}
	if o.idlePause != "" {
		body["idle_pause"] = o.idlePause
	}
	return body
}

func (a *App) runBranchFork(cmd *cobra.Command, args []string, o branchForkOpts, noWait bool) error {
	srcArg := args[0]
	if i := strings.LastIndex(srcArg, "/"); i >= 0 {
		srcArg = srcArg[i+1:]
	}
	src, err := domain.ParseName(srcArg)
	if err != nil {
		return err
	}
	if err := validateAccessFlag(o.access); err != nil {
		return err
	}
	isForkAt, err := validateForkAtFlags(cmd, o)
	if err != nil {
		return err
	}
	if !o.dryRun && len(args) < 2 {
		return fmt.Errorf("accepts 2 arg(s) (<source-branch> <new-name>), received %d", len(args))
	}
	var dst domain.Name
	if len(args) >= 2 {
		dst, err = domain.ParseName(args[1])
		if err != nil {
			return err
		}
	}
	if cmd.Flags().Changed("idle-pause") {
		if _, err := domain.ParseIdlePause(o.idlePause); err != nil {
			return err
		}
	}
	sql, err := readOptionalInitSQL(o.initSQL, o.initFile)
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	body := buildForkRequestBody(cmd, dst, len(args) >= 2, o, sql, isForkAt)
	path := "/v1/branches/" + src.String() + "/fork"
	if o.dryRun {
		body["dry_run"] = true
		var preview historyRestorePreview
		if err := c.Do(cmd.Context(), "POST", path, body, &preview); err != nil {
			return err
		}
		return a.printHistoryPreview("Source", src.String(), preview)
	}
	if err := a.start(cmd.Context(), c, "POST", path, body, noWait); err != nil || noWait {
		return err
	}
	return a.showBranch(cmd, c, dst)
}

func (a *App) branchListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List branches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runBranchList(cmd)
		},
	}
}

func (a *App) runBranchList(cmd *cobra.Command) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	var out struct {
		Items []branchView `json:"items"`
	}
	if err := c.Do(cmd.Context(), "GET", "/v1/branches", nil, &out); err != nil {
		return err
	}
	if a.output == "json" {
		return a.printJSON(out.Items)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATUS\tBASE\tRUNTIME\tNODE\tPORT\tUSED\tEXPIRES")
	for _, b := range out.Items {
		used := "-"
		if b.Storage != nil {
			used = HumanBytes(b.Storage.Used)
		}
		status := b.Status
		if b.StatsUpdating {
			status += " (updating stats)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", orValue(b.ID, b.Name), status, b.Base, b.Runtime, b.Node, b.Connection.Port, used, orDash(b.ExpiresAt))
	}
	return tw.Flush()
}

func (a *App) branchDSNCommand() *cobra.Command {
	var viaProxy, wake bool
	var wakeTimeout time.Duration
	dsn := &cobra.Command{
		Use: "dsn <name>", Short: "Print the connection URL (includes the password)", Args: cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			if wakeTimeout <= 0 {
				return fmt.Errorf("invalid --wake-timeout %s: must be positive", wakeTimeout)
			}
			var out struct {
				DSN string `json:"dsn"`
			}
			path := "/v1/branches/" + n.String() + "/dsn"
			q := url.Values{}
			if viaProxy {
				q.Set("via", "proxy")
			}
			if wake {
				q.Set("wake", "true")
				q.Set("wake_timeout", wakeTimeout.String())
			}
			if enc := q.Encode(); enc != "" {
				path += "?" + enc
			}
			if err := c.Do(cmd.Context(), "GET", path, nil, &out); err != nil {
				return err
			}
			fmt.Fprintln(a.Stdout, out.DSN)
			return nil
		}),
	}
	dsn.Flags().BoolVar(&viaProxy, "proxy", false, "through this node's proxy (user name selects the branch)")
	dsn.Flags().BoolVar(&wake, "wake", false, "wake the branch if it is paused and wait until it is ready")
	dsn.Flags().DurationVar(&wakeTimeout, "wake-timeout", 120*time.Second, "max time to wait when waking a paused branch")
	return dsn
}

func (a *App) branchActionCommand(use, short, method, suffix string, noWait *bool, aliases ...string) *cobra.Command {
	return &cobra.Command{
		Use: use, Aliases: aliases, Short: short, Args: cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			return a.start(cmd.Context(), c, method, "/v1/branches/"+n.String()+suffix, nil, *noWait)
		}),
	}
}

func (a *App) branchRecreateCommand(noWait *bool) *cobra.Command {
	var recreateNode string
	recreate := &cobra.Command{
		Use:   "recreate <name>",
		Short: "Build a lost branch again on another node (same name and credentials, from the reset point)",
		Args:  cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			path := "/v1/branches/" + n.String() + "/recreate"
			if recreateNode != "" {
				path += "?node=" + url.QueryEscape(recreateNode)
			}
			if err := a.start(cmd.Context(), c, "POST", path, nil, *noWait); err != nil || *noWait {
				return err
			}
			return a.showBranch(cmd, c, n)
		}),
	}
	recreate.Flags().StringVar(&recreateNode, "node", "", "node to build it on (default: chosen by load)")
	return recreate
}

func (a *App) branchExtendCommand() *cobra.Command {
	return &cobra.Command{
		Use: "extend <name> <ttl>", Short: "Push the expiry to now + ttl", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
				var b branchView
				if err := c.Do(cmd.Context(), "PATCH", "/v1/branches/"+n.String(), map[string]any{"ttl": args[1]}, &b); err != nil {
					return err
				}
				fmt.Fprintf(a.Stdout, "%s expires at %s\n", n, orDash(b.ExpiresAt))
				return nil
			})(cmd, args)
		},
	}
}

func validateAccessFlag(access string) error {
	if access != "" && !domain.ValidAccess(access) {
		return fmt.Errorf("--access: %q is neither %s nor %s", access, domain.AccessPrivate, domain.AccessOpen)
	}
	return nil
}

func readOptionalInitSQL(inline, file string) (string, error) {
	if file == "" {
		return inline, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func setOptionalString(body map[string]any, key, val string) {
	if val != "" {
		body[key] = val
	}
}

// createUpgraded creates a branch on another runtime: the operation creates it
// and upgrades it, and carries the upgrade's result.
func (a *App) createUpgraded(cmd *cobra.Command, c Client, n domain.Name, body map[string]any, noWait bool) error {
	op, err := a.startOp(cmd.Context(), c, "POST", "/v1/branches", body, noWait)
	if err != nil || noWait {
		return err
	}
	if op.State == "failed" {
		a.reportUpgrade(n.String(), op)
		return fmt.Errorf("%s failed: %s", op.Kind, op.Error)
	}
	if a.output != "json" {
		a.reportUpgrade(n.String(), op)
	}
	return a.showBranch(cmd, c, n)
}

func (a *App) showBranch(cmd *cobra.Command, c Client, n domain.Name) error {
	var b branchView
	if err := c.Do(cmd.Context(), "GET", "/v1/branches/"+n.String(), nil, &b); err != nil {
		return err
	}
	if a.output == "json" {
		return a.printJSON(b)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "Name:\t%s\n", orValue(b.ID, b.Name))
	fmt.Fprintf(tw, "Status:\t%s\n", b.Status)
	if b.Access != "" {
		fmt.Fprintf(tw, "Access:\t%s\n", b.Access)
	}
	if b.Reason != nil {
		fmt.Fprintf(tw, "Reason:\t%s\n", *b.Reason)
	}
	fmt.Fprintf(tw, "Recording:\t%s\n", map[bool]string{true: "on (since creation)", false: "off"}[b.Record])
	fmt.Fprintf(tw, "Base:\t%s @ %s\n", b.Base, b.Snapshot)
	if b.ParentBranch != nil && *b.ParentBranch != "" {
		if b.ParentSnapshot != nil && *b.ParentSnapshot != "" {
			fmt.Fprintf(tw, "Parent:\t%s @ %s\n", *b.ParentBranch, *b.ParentSnapshot)
		} else {
			fmt.Fprintf(tw, "Parent:\t%s\n", *b.ParentBranch)
		}
	}
	if b.BaseRuntime != "" && b.BaseRuntime != b.Runtime {
		fmt.Fprintf(tw, "Runtime:\t%s (upgraded; the base runs %s)\n", b.Runtime, b.BaseRuntime)
	} else {
		fmt.Fprintf(tw, "Runtime:\t%s\n", b.Runtime)
	}
	if b.StatsUpdating {
		fmt.Fprintf(tw, "Stats:\tupdating in background (branch is ready to use)\n")
	}
	if b.StatsWarning != nil && *b.StatsWarning != "" {
		fmt.Fprintf(tw, "Stats warning:\t%s\n", *b.StatsWarning)
	}
	fmt.Fprintf(tw, "Connect:\t%s:%d  user %s  (password: db-branch branch dsn %s)\n", b.Connection.Host, b.Connection.Port, b.Connection.User, b.Name)
	fmt.Fprintf(tw, "Idle pause:\t%s\n", idlePauseText(b.IdlePause))
	if b.PausedReason != nil && *b.PausedReason != "" {
		fmt.Fprintf(tw, "Paused reason:\t%s\n", *b.PausedReason)
	}
	if b.LastConnectedAt != nil && *b.LastConnectedAt != "" {
		fmt.Fprintf(tw, "Last connected:\t%s\n", *b.LastConnectedAt)
	}
	fmt.Fprintf(tw, "Expires:\t%s\n", orDash(b.ExpiresAt))
	if b.Storage != nil {
		fmt.Fprintf(tw, "Storage:\t%s own, %s total\n", HumanBytes(b.Storage.Used), HumanBytes(b.Storage.Referenced))
	}
	return tw.Flush()
}

func orValue(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func idlePauseText(v *string) string {
	if v == nil || *v == "" {
		return "inherit"
	}
	return *v
}

func parseIdlePauseBody(raw string) (any, error) {
	d, err := domain.ParseIdlePause(raw)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, nil
	}
	return domain.FormatIdlePause(d), nil
}

func (a *App) runAutoPauseSetting(cmd *cobra.Command, c Client, path, kind, name string, changed bool, raw string, outPtr any, idlePausePtr func() *string) error {
	if changed {
		val, err := parseIdlePauseBody(raw)
		if err != nil {
			return err
		}
		if err := c.Do(cmd.Context(), "PATCH", path, map[string]any{"idle_pause": val}, outPtr); err != nil {
			return err
		}
	} else {
		if err := c.Do(cmd.Context(), "GET", path, nil, outPtr); err != nil {
			return err
		}
	}
	if a.output == "json" {
		return a.printJSON(outPtr)
	}
	fmt.Fprintf(a.Stdout, "%s %s: idle_pause=%s\n", kind, name, idlePauseText(idlePausePtr()))
	return nil
}

func (a *App) branchAutoPauseCommand() *cobra.Command {
	var idlePause string
	cmd := &cobra.Command{
		Use:   "auto-pause <name> [--idle-pause <duration|off|inherit>]",
		Short: "Show or set a branch's idle auto-pause override",
		Args:  cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			var b branchView
			return a.runAutoPauseSetting(cmd, c, "/v1/branches/"+n.String(), "branch", n.String(), cmd.Flags().Changed("idle-pause"), idlePause, &b, func() *string { return b.IdlePause })
		}),
	}
	cmd.Flags().StringVar(&idlePause, "idle-pause", "", "idle duration before auto-pause (e.g. 30m), off, or inherit")
	return cmd
}
