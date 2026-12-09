package cli

import (
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
)

type clusterView struct {
	Mode string `json:"mode"`
	// Self is the name of the node answering.
	Self     string `json:"self"`
	Leader   string `json:"leader"`
	Protocol int    `json:"protocol"`
	// ServiceIDs are the db-branch uid/gid the cluster uses.
	ServiceIDs domain.ServiceIDs `json:"service_ids"`
	Nodes      []clusterNodeView `json:"nodes"`
}

type clusterNodeView struct {
	Name       string                               `json:"name"`
	Host       string                               `json:"host"`
	Version    string                               `json:"version"`
	Leader     bool                                 `json:"leader"`
	Voter      bool                                 `json:"voter"`
	Down       bool                                 `json:"down"`
	LastSeen   *string                              `json:"last_seen"`
	PoolSize   uint64                               `json:"pool_size"`
	PoolFree   uint64                               `json:"pool_free"`
	Runtimes   []string                             `json:"runtimes"`
	Extensions map[string][]domain.InstalledExtension `json:"extensions,omitempty"`
	Protocol   int                                  `json:"protocol"`
	IDProblem  string                               `json:"id_problem"`
	System     struct {
		Arch   string `json:"arch,omitempty"`
		Distro string `json:"distro"`
		OS     string `json:"os"`
		Kernel string `json:"kernel"`
		ZFS    string `json:"zfs"`
	} `json:"system"`
}

func (a *App) clusterCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "cluster", Short: "Form and inspect a cluster of nodes"}
	var force bool
	remove := a.clusterRemoveCommand(&force)
	leave := a.clusterLeaveCommand(&force)
	for _, c := range []*cobra.Command{remove, leave} {
		c.Flags().BoolVar(&force, "force", false, "forget the records of the bases, copies and branches the node still holds")
	}
	cmd.AddCommand(
		a.clusterAlignIDsCommand(),
		remove,
		leave,
		a.clusterInitCommand(),
		a.clusterJoinCommand(),
		a.clusterTokenCommand(),
		a.clusterStatusCommand(),
	)
	return cmd
}

func (a *App) withClusterConfig(f func(cmd *cobra.Command, cfg config.Config, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		cfg, err := a.loadConfig()
		if err != nil {
			return err
		}
		return f(cmd, cfg, args)
	}
}

func (a *App) clusterJoinCommand() *cobra.Command {
	var token string
	join := &cobra.Command{
		Use:   "join <member-address:7070> --token <token>",
		Short: "Join an existing cluster (run as root on the new node)",
		Args:  cobra.ExactArgs(1),
		RunE: a.withClusterConfig(func(cmd *cobra.Command, cfg config.Config, args []string) error {
			if token == "" {
				return fmt.Errorf("--token is required (run `db-branch cluster token` on a member)")
			}
			if err := a.ClusterJoin(cmd.Context(), cfg, args[0], token); err != nil {
				return err
			}
			fmt.Fprintln(a.Stdout, "Joining; the agent restarted and will join shortly (as a non-voter first). Check: db-branch cluster status")
			return nil
		}),
	}
	join.Flags().StringVar(&token, "token", "", "join token from `db-branch cluster token`")
	return join
}

func (a *App) clusterAlignIDsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "align-ids",
		Short: "Give this node's db-branch user and group the ids the cluster uses (run as root)",
		Long: "Stops db-branch and its database servers on this node, changes the db-branch user and group to the\n" +
			"uid/gid the cluster agreed on, re-owns the files db-branch owns here and restarts the agent. Refuses\n" +
			"(changing nothing) when another account on this node already has those ids. The agent must be running.",
		Args: cobra.NoArgs,
		RunE: a.withClusterConfig(func(cmd *cobra.Command, cfg config.Config, _ []string) error {
			return a.runClusterAlignIDs(cmd, cfg)
		}),
	}
}

func (a *App) runClusterAlignIDs(cmd *cobra.Command, cfg config.Config) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	var v clusterView
	if err := c.Do(cmd.Context(), "GET", "/v1/cluster", nil, &v); err != nil {
		return err
	}
	if !v.ServiceIDs.Valid() {
		return fmt.Errorf("the cluster has not recorded its db-branch ids yet (it does so once every node is upgraded); nothing to align")
	}
	res, err := a.ClusterAlignIDs(cmd.Context(), cfg, v.ServiceIDs)
	if err != nil {
		return err
	}
	if !res.Changed {
		fmt.Fprintf(a.Stdout, "Already %s, as in the cluster.\n", res.To)
		return nil
	}
	fmt.Fprintf(a.Stdout, "Changed the db-branch user and group from %s to %s and restarted the agent.\n", res.From, res.To)
	return nil
}

func (a *App) clusterRemoveCommand(force *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <node>",
		Short: "Remove a failed or retired node from the cluster",
		Long: "Takes the node out of the Raft configuration and the node list. Refused while the node still holds\n" +
			"bases, copies or branches, or when the voters left would have no healthy majority. With --force, the\n" +
			"records of what the node held are forgotten (the data on the node is not touched).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.clusterRemove(cmd, args[0], *force)
		},
	}
}

func (a *App) clusterLeaveCommand(force *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "leave",
		Short: "Remove this node from the cluster (not on the leader)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runClusterLeave(cmd, *force)
		},
	}
}

func (a *App) runClusterLeave(cmd *cobra.Command, force bool) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	var v clusterView
	if err := c.Do(cmd.Context(), "GET", "/v1/cluster", nil, &v); err != nil {
		return err
	}
	if v.Mode != "cluster" {
		return fmt.Errorf("this node is not in a cluster")
	}
	if v.Self == "" {
		return fmt.Errorf("this node's agent does not report its name (an older version?); run `db-branch cluster remove <node>` on another node")
	}
	if v.Self == v.Leader {
		return fmt.Errorf("%s leads the cluster; run `db-branch cluster remove %s` on another node", v.Self, v.Self)
	}
	return a.clusterRemove(cmd, v.Self, force)
}

func (a *App) clusterTokenCommand() *cobra.Command {
	var tokenTTL string
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Issue a single-use join token (replaces the previous one)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runClusterToken(cmd, tokenTTL)
		},
	}
	tokenCmd.Flags().StringVar(&tokenTTL, "ttl", "", "how long the join token stays valid (default from cluster.join_token_ttl, 24h)")
	return tokenCmd
}

func (a *App) runClusterToken(cmd *cobra.Command, tokenTTL string) error {
	var reqBody any
	if tokenTTL != "" {
		d, err := time.ParseDuration(tokenTTL)
		if err != nil || d <= 0 {
			return fmt.Errorf("invalid --ttl %q: use a positive duration such as 24h", tokenTTL)
		}
		reqBody = map[string]string{"ttl": tokenTTL}
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var out struct {
		Token     string  `json:"token"`
		ExpiresAt *string `json:"expires_at,omitempty"`
	}
	if err := c.Do(cmd.Context(), "POST", "/v1/cluster/token", reqBody, &out); err != nil {
		return err
	}
	if a.output == "json" {
		return a.printJSON(out)
	}
	expNote := ""
	if out.ExpiresAt != nil && *out.ExpiresAt != "" {
		expNote = fmt.Sprintf(" (single-use, expires %s)", *out.ExpiresAt)
	}
	fmt.Fprintf(a.Stdout, "%s\n\nOn the new node%s: sudo db-branch cluster join <this-node>:7070 --token %s\n", out.Token, expNote, out.Token)
	return nil
}

func (a *App) clusterInitCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Turn this node into a one-node cluster others can join (run as root)",
		Args:  cobra.NoArgs,
		RunE: a.withClusterConfig(func(cmd *cobra.Command, cfg config.Config, _ []string) error {
			if err := a.ClusterInit(cmd.Context(), cfg); err != nil {
				return err
			}
			fmt.Fprintln(a.Stdout, "Cluster created. Invite nodes with: db-branch cluster token")
			return nil
		}),
	}
}

func (a *App) clusterStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show members and the leader",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runClusterStatus(cmd)
		},
	}
}

func (a *App) runClusterStatus(cmd *cobra.Command) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	var v clusterView
	if err := c.Do(cmd.Context(), "GET", "/v1/cluster", nil, &v); err != nil {
		return err
	}
	if a.output == "json" {
		return a.printJSON(v)
	}
	if err := a.printClusterStatusTable(v.Nodes); err != nil {
		return err
	}
	a.printClusterStatusNotes(v)
	return nil
}

func (a *App) printClusterStatusTable(nodes []clusterNodeView) error {
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tHOST\tROLE\tVOTING\tSTATE\tPOOL FREE\tENGINES\tOS\tVERSION")
	for _, n := range nodes {
		role, state, voting := "follower", "up", "non-voter"
		if n.Leader {
			role = "leader"
		}
		if n.Voter {
			voting = "voter"
		}
		if n.Down {
			state = "down"
		}
		engines := strings.Join(n.Runtimes, ",")
		if engines == "" {
			engines = "-"
		}
		distro := n.System.Distro
		if distro == "" {
			distro = "unknown"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n.Name, n.Host, role, voting, state, HumanBytes(n.PoolFree), engines, distro, n.Version)
	}
	return tw.Flush()
}

func (a *App) printClusterStatusNotes(v clusterView) {
	if v.ServiceIDs.Valid() {
		fmt.Fprintf(a.Stdout, "\nThe cluster runs db-branch as %s.\n", v.ServiceIDs)
	}
	for _, n := range v.Nodes {
		if n.IDProblem != "" {
			fmt.Fprintf(a.Stdout, "\nPROBLEM on %s: %s\nIt takes no new branches or replicas until fixed.\n", n.Name, n.IDProblem)
		}
	}
	for _, n := range v.Nodes {
		if n.Protocol > v.Protocol {
			fmt.Fprintf(a.Stdout, "\nUpgrading: the cluster runs protocol %d until every node is upgraded; newer features wait until then.\n", v.Protocol)
			break
		}
	}
}

// clusterRemove asks the cluster to remove node and reports what it forgot.
func (a *App) clusterRemove(cmd *cobra.Command, node string, force bool) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	path := "/v1/cluster/nodes/" + url.PathEscape(node)
	if force {
		path += "?force=true"
	}
	var rep struct {
		Branches []string `json:"branches"`
		Bases    []string `json:"bases"`
		Replicas []string `json:"replicas"`
		Orphaned []string `json:"orphaned"`
	}
	if err := c.Do(cmd.Context(), "DELETE", path, nil, &rep); err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "Removed node %s from the cluster.\n", node)
	for _, l := range []struct {
		what  string
		names []string
	}{{"branches", rep.Branches}, {"bases", rep.Bases}, {"copies of bases", rep.Replicas}} {
		if len(l.names) > 0 {
			fmt.Fprintf(a.Stdout, "Forgot %s: %s\n", l.what, strings.Join(l.names, ", "))
		}
	}
	if len(rep.Orphaned) > 0 {
		fmt.Fprintf(a.Stdout, "Copies of %s remain on other nodes, no longer managed by db-branch; delete them there when they are not needed.\n", strings.Join(rep.Orphaned, ", "))
	}
	return nil
}
