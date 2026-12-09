package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/spf13/cobra"
)

type moduleView struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Wanted  bool   `json:"wanted"`
	Kind    string `json:"kind,omitempty"`
	Source  string `json:"source,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Tag     string `json:"tag,omitempty"`
	Beta    bool   `json:"beta,omitempty"`
	// Discontinued: no longer offered; an existing install keeps working.
	Discontinued bool `json:"discontinued,omitempty"`
	Nodes        []struct {
		Node    string `json:"node"`
		Loaded  string `json:"loaded"`
		Current bool   `json:"current"`
		Problem string `json:"problem,omitempty"`
	} `json:"nodes"`
}

func (a *App) moduleCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "module", Short: "Manage cluster modules and local runtime modules"}
	cmd.AddCommand(
		a.moduleInstallCommand(),
		a.moduleRemoveCommand(),
		a.moduleForgetCommand(),
		a.moduleListCommand(),
		a.moduleTrustCommand(),
	)
	return cmd
}

func (a *App) moduleInstallCommand() *cobra.Command {
	var (
		version   string
		trustKey  string
		upgrade   bool
		noRestart bool
	)
	install := &cobra.Command{
		Use:   "install <name|github.com/owner/repo[@tag]>",
		Short: "Install a cluster APT module or a local runtime module from GitHub Releases",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runModuleInstall(cmd.Context(), args[0], version, trustKey, upgrade, noRestart)
		},
	}
	install.Flags().StringVar(&version, "version", "", "package version for cluster APT modules (default: the newest available)")
	install.Flags().StringVar(&trustKey, "trust-key", "", "expected SHA-256 fingerprint (sha256:<64hex>) for trusting an unknown runtime module signing key")
	install.Flags().BoolVar(&upgrade, "upgrade", false, "upgrade an already installed local runtime module")
	install.Flags().BoolVar(&noRestart, "no-restart", false, "do not restart db-branch.service after installing a local runtime module")
	return install
}

func (a *App) runModuleInstall(ctx context.Context, target, version, trustKey string, upgrade, noRestart bool) error {
	if isRuntimeInstallTarget(target) {
		if version != "" {
			return exitError(exitCodeUsage, fmt.Errorf("--version is only for cluster APT modules; specify @<tag> on the GitHub reference"))
		}
		return a.runRuntimeModuleInstall(ctx, target, trustKey, upgrade, noRestart)
	}
	if trustKey != "" || upgrade || noRestart {
		return exitError(exitCodeUsage, fmt.Errorf("--trust-key, --upgrade, and --no-restart are only for local runtime modules (github.com/<owner>/<repo>)"))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var m moduleView
	if err := c.Do(ctx, "POST", "/v1/modules", map[string]any{"name": target, "version": version}, &m); err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "module %s %s: every node installs it and restarts its agent; see `db-branch module list`\n", m.Name, m.Version)
	return nil
}

func (a *App) moduleRemoveCommand() *cobra.Command {
	var (
		removeRuntime   bool
		removeNoRestart bool
	)
	remove := &cobra.Command{
		Use:   "remove <name|engine>",
		Short: "Remove a cluster module or a locally installed runtime module",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runModuleRemove(cmd.Context(), args[0], removeRuntime, removeNoRestart)
		},
	}
	remove.Flags().BoolVar(&removeRuntime, "runtime", false, "remove a locally installed runtime module")
	remove.Flags().BoolVar(&removeNoRestart, "no-restart", false, "do not restart db-branch.service after removing a local runtime module")
	return remove
}

func (a *App) runModuleRemove(ctx context.Context, name string, removeRuntime, removeNoRestart bool) error {
	if !removeRuntime {
		handled, err := a.tryRemoveClusterModule(ctx, name, removeNoRestart)
		if err != nil || handled {
			return err
		}
	}
	isLocal := removeRuntime
	if !isLocal && !a.useRemoteTransport() {
		var err error
		isLocal, err = a.hasLocalRuntimeModule(name)
		if err != nil {
			return err
		}
	}
	if isLocal {
		return a.runRuntimeModuleRemove(ctx, name, removeNoRestart)
	}
	if removeNoRestart {
		return exitError(exitCodeUsage, fmt.Errorf("--no-restart is only for local runtime modules"))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	return deleteClusterModule(ctx, c, name)
}

func (a *App) tryRemoveClusterModule(ctx context.Context, name string, removeNoRestart bool) (bool, error) {
	c, target, ok, err := a.clusterModuleRemoveTarget(ctx, name)
	if err != nil || !ok {
		return false, err
	}
	if removeNoRestart {
		return true, exitError(exitCodeUsage, fmt.Errorf("--no-restart is only for local runtime modules"))
	}
	if err := deleteClusterModule(ctx, c, target); err != nil {
		return true, err
	}
	if a.output == "json" {
		return true, a.printJSON(map[string]any{"name": target, "wanted": false})
	}
	fmt.Fprintf(a.Stdout, "module %s: removed from cluster; every node uninstalls it and restarts its agent; see `db-branch module list`\n", target)
	return true, nil
}

func (a *App) moduleForgetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "forget <name>",
		Short: "Forget a removed cluster module so it is no longer listed",
		Long:  "Delete the cluster record of a module whose state is removed. Only removed modules can be forgotten; to install a module again, run `db-branch module install <name>`.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runModuleForget(cmd.Context(), args[0])
		},
	}
}

func (a *App) runModuleForget(ctx context.Context, name string) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	if err := c.Do(ctx, "POST", "/v1/modules/"+url.PathEscape(name)+"/forget", nil, nil); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
			return exitError(exitCodeConflict, err)
		}
		return err
	}
	if a.output == "json" {
		return a.printJSON(map[string]any{"name": name, "forgotten": true})
	}
	fmt.Fprintf(a.Stdout, "Forgot module %s (the cluster no longer lists it)\n", name)
	return nil
}

func (a *App) moduleListCommand() *cobra.Command {
	var listRuntime bool
	list := &cobra.Command{
		Use: "list", Short: "List cluster modules and locally installed runtime modules", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runModuleList(cmd.Context(), listRuntime)
		},
	}
	list.Flags().BoolVar(&listRuntime, "runtime", false, "list locally installed runtime modules only")
	return list
}

func (a *App) runModuleList(ctx context.Context, listRuntime bool) error {
	if listRuntime {
		return a.runRuntimeModuleList()
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var out struct {
		Items []moduleView `json:"items"`
	}
	apiErr := c.Do(ctx, "GET", "/v1/modules", nil, &out)
	if a.output == "json" {
		if apiErr != nil {
			return apiErr
		}
		return a.printJSON(out.Items)
	}
	if a.RuntimeModules == nil {
		if apiErr != nil {
			return apiErr
		}
		return a.printClusterModulesTable(out.Items)
	}
	var httpErr *APIError
	if errors.As(apiErr, &httpErr) {
		return apiErr
	}
	svc, err := a.rtService(nil)
	if err != nil {
		return err
	}
	if apiErr != nil {
		fmt.Fprintf(a.Stderr, "Note: agent unreachable (%v); showing local runtime modules only.\n", apiErr)
	} else {
		fmt.Fprintln(a.Stdout, "CLUSTER MODULES")
		if err := a.printClusterModulesTable(out.Items); err != nil {
			return err
		}
		fmt.Fprintln(a.Stdout)
	}
	fmt.Fprintln(a.Stdout, "RUNTIME MODULES (LOCAL NODE)")
	return a.printRuntimeModulesTable(svc.List())
}

func (a *App) moduleTrustCommand() *cobra.Command {
	trust := &cobra.Command{
		Use:   "trust",
		Short: "Manage trusted Ed25519 public keys for local runtime modules",
	}
	var expectedFP string
	add := &cobra.Command{
		Use:   "add <key_id> <pub-file|->",
		Short: "Register a trusted Ed25519 public key (run as root)",
		Args:  cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			return a.runTrustAdd(args[0], args[1], expectedFP)
		},
	}
	add.Flags().StringVar(&expectedFP, "fingerprint", "", "expected SHA-256 fingerprint (sha256:<64hex>)")
	list := &cobra.Command{
		Use:   "list",
		Short: "List trusted Ed25519 public keys",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return a.runTrustList()
		},
	}
	remove := &cobra.Command{
		Use:   "remove <key_id>",
		Short: "Remove a trusted Ed25519 public key (run as root)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runTrustRemove(cmd.Context(), args[0])
		},
	}
	trust.AddCommand(add, list, remove)
	return trust
}

func deleteClusterModule(ctx context.Context, c Client, target string) error {
	if err := c.Do(ctx, "DELETE", "/v1/modules/"+url.PathEscape(target), nil, nil); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
			return exitError(exitCodeConflict, err)
		}
		return err
	}
	return nil
}

func (a *App) clusterModuleRemoveTarget(ctx context.Context, name string) (Client, string, bool, error) {
	if a.Client == nil && !a.useRemoteTransport() {
		return nil, "", false, nil
	}
	c, err := a.client()
	if err != nil {
		if a.useRemoteTransport() {
			return nil, "", false, err
		}
		return nil, "", false, nil
	}
	var out struct {
		Items []moduleView `json:"items"`
	}
	if err := c.Do(ctx, "GET", "/v1/modules", nil, &out); err != nil {
		if a.useRemoteTransport() {
			return nil, "", false, err
		}
		return nil, "", false, nil
	}
	rtName := domain.RuntimeModuleName(name)
	for _, m := range out.Items {
		if m.Name == name && (m.Kind != domain.ModuleKindRuntime || m.Source == domain.SourceGitHub || m.Source == domain.SourceAPT) {
			return c, m.Name, true, nil
		}
		if m.Name == rtName && (m.Source == domain.SourceGitHub || m.Source == domain.SourceAPT) {
			return c, m.Name, true, nil
		}
	}
	return nil, "", false, nil
}

func (a *App) printClusterModulesTable(items []moduleView) error {
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MODULE\tVERSION\tSTATE\tNODES")
	for _, m := range items {
		name := m.Name
		if m.Beta {
			name += " (beta)"
		}
		if m.Discontinued {
			name += " (discontinued)"
		}
		state, done := "enabled", 0
		if !m.Wanted {
			state = "removed"
		}
		var nodes []string
		for _, n := range m.Nodes {
			mark := n.Node
			if n.Current {
				done++
			} else if n.Problem != "" {
				mark += "(error: " + n.Problem + ")"
			} else if m.Wanted {
				mark += "(pending)"
			}
			nodes = append(nodes, mark)
		}
		if m.Wanted {
			state = fmt.Sprintf("%s %d/%d", state, done, len(m.Nodes))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, m.Version, state, strings.Join(nodes, ","))
	}
	return tw.Flush()
}

func (a *App) settingsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "settings", Short: "Show and change cluster-wide settings"}
	show := &cobra.Command{
		Use: "list", Short: "Show every setting", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			var out struct {
				Items []struct {
					Scope    string `json:"scope"`
					Settings []struct {
						Key     string `json:"key"`
						Value   string `json:"value"`
						Default string `json:"default"`
						// SecretSet: a secret's value is never returned, only whether one is stored.
						SecretSet *bool `json:"secret_set"`
					} `json:"settings"`
				} `json:"items"`
			}
			if err := c.Do(cmd.Context(), "GET", "/v1/settings", nil, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(out.Items)
			}
			tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "SCOPE\tKEY\tVALUE\tDEFAULT")
			for _, sc := range out.Items {
				for _, s := range sc.Settings {
					if s.SecretSet != nil && *s.SecretSet {
						s.Value = "(set)"
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sc.Scope, s.Key, orDash(&s.Value), orDash(&s.Default))
				}
			}
			return tw.Flush()
		},
	}
	var clear []string
	set := &cobra.Command{
		Use: "set <scope> <key>=<value>...", Short: "Change settings (scope: core or a module; an empty value restores the default, except for a secret: remove it with --clear <key>)",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) < 2 && len(clear) == 0 {
				return errors.New("give key=value or --clear <key>")
			}
			values := map[string]string{}
			for _, kv := range args[1:] {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("%q: use key=value", kv)
				}
				values[k] = v
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			body := map[string]any{"values": values}
			if len(clear) > 0 {
				body["clear"] = clear
			}
			return c.Do(cmd.Context(), "PUT", "/v1/settings/"+args[0], body, nil)
		},
	}
	set.Flags().StringSliceVar(&clear, "clear", nil, "remove a secret setting (repeatable)")
	cmd.AddCommand(show, set)
	return cmd
}
