package cli

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

type runtimeList struct {
	Items []struct {
		Runtime string `json:"runtime"`
		Engine  string `json:"engine"`
	} `json:"items"`
}

func (a *App) runtimeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "runtime", Short: "Manage database engine versions"}

	withRef := func(f func(cmd *cobra.Command, c Client, ref domain.RuntimeRef) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			ref, err := parseRuntimeArg(args[0])
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			return f(cmd, c, ref)
		}
	}
	list := func(path string) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			var out runtimeList
			if err := c.Do(cmd.Context(), "GET", path, nil, &out); err != nil {
				return err
			}
			for _, r := range out.Items {
				if len(args) == 0 || r.Engine == args[0] {
					fmt.Fprintln(a.Stdout, r.Runtime)
				}
			}
			return nil
		}
	}
	cmd.AddCommand(
		&cobra.Command{Use: "available [mysql|postgres]", Short: "List versions that can be installed",
			Args: cobra.MaximumNArgs(1), RunE: list("/v1/runtimes/available")},
		&cobra.Command{Use: "list", Short: "List installed versions", Args: cobra.NoArgs, RunE: list("/v1/runtimes")},
		&cobra.Command{Use: "install <engine@version>", Short: "Install a version (in a cluster: on every node, fetched from the leader)", Args: cobra.ExactArgs(1),
			RunE: withRef(func(cmd *cobra.Command, c Client, ref domain.RuntimeRef) error {
				op, err := a.startOp(cmd.Context(), c, "POST", "/v1/runtimes", map[string]any{"runtime": ref.String()}, false)
				if err != nil {
					return err
				}
				if op.State == "failed" {
					return a.reportRuntimeInstallFailure(op)
				}
				if a.output == "json" {
					if len(op.Result) > 0 {
						var res domain.RuntimeInstallResult
						if json.Unmarshal(op.Result, &res) == nil {
							return a.printJSON(res)
						}
					}
					return a.printJSON(domain.NewRuntimeInstallResult(ref, "", nil))
				}
				fmt.Fprintf(a.Stdout, "installed %s\n", ref)
				return nil
			})},
		&cobra.Command{Use: "remove <engine@version>", Short: "Remove a version (in a cluster: from every node where nothing uses it)", Args: cobra.ExactArgs(1),
			RunE: withRef(func(cmd *cobra.Command, c Client, ref domain.RuntimeRef) error {
				if err := c.Do(cmd.Context(), "DELETE", "/v1/runtimes/"+string(ref.Engine)+"/"+ref.Version, nil, nil); err != nil {
					return err
				}
				fmt.Fprintf(a.Stdout, "removed %s\n", ref)
				return nil
			})},
	)
	return cmd
}

func (a *App) reportRuntimeInstallFailure(op operationJSON) error {
	if len(op.Result) > 0 {
		var res domain.RuntimeInstallResult
		if json.Unmarshal(op.Result, &res) == nil {
			if a.output == "json" {
				_ = a.printJSON(res)
			} else {
				for _, n := range res.Nodes {
					if n.Distro != "" {
						fmt.Fprintf(a.Stderr, "node %s (%s): %s\n", n.Node, n.Distro, n.Error)
					} else {
						fmt.Fprintf(a.Stderr, "node %s: %s\n", n.Node, n.Error)
					}
					for _, issue := range n.Issues {
						fmt.Fprintf(a.Stderr, "  - %s\n", issue.Format())
					}
				}
				if len(res.Nodes) == 0 {
					for _, issue := range res.Issues {
						fmt.Fprintf(a.Stderr, "  - %s\n", issue.Format())
					}
				}
				if res.Suggestion != "" {
					fmt.Fprintf(a.Stderr, "Next step: %s\n", res.Suggestion)
				}
			}
			if res.Code != "" {
				return fmt.Errorf("%s failed (%s): %s", op.Kind, res.Code, op.Error)
			}
		}
	}
	return fmt.Errorf("%s failed: %s", op.Kind, op.Error)
}
