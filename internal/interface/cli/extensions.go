package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

func (a *App) runtimeExtensionCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "extension", Short: "Manage PostgreSQL runtime extensions"}

	withRef := func(f func(cmd *cobra.Command, c Client, ref domain.RuntimeRef, rest []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			ref, err := parseRuntimeArg(args[0])
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			return f(cmd, c, ref, args[1:])
		}
	}

	extBasePath := func(ref domain.RuntimeRef) string {
		return "/v1/runtimes/" + url.PathEscape(string(ref.Engine)) + "/" + url.PathEscape(ref.Version) + "/extensions"
	}

	cmd.AddCommand(
		&cobra.Command{
			Use:   "available <postgres@version>",
			Short: "List PostgreSQL extensions available for a runtime",
			Args:  cobra.ExactArgs(1),
			RunE: withRef(func(cmd *cobra.Command, c Client, ref domain.RuntimeRef, _ []string) error {
				var res domain.AvailableExtensionReport
				if err := c.Do(cmd.Context(), "GET", extBasePath(ref)+"/available", nil, &res); err != nil {
					return err
				}
				for _, w := range res.Warnings {
					_, _ = fmt.Fprintf(a.Stderr, "warning: %s\n", w)
				}
				if a.output == "json" {
					return a.printJSON(res)
				}
				for _, it := range res.Items {
					tags := []string{}
					if it.Version != "" {
						tags = append(tags, it.Version)
					}
					if it.Installed {
						tags = append(tags, "installed")
					}
					if it.Preload {
						tags = append(tags, "preload")
					}
					if !it.Compatible {
						tags = append(tags, "unavailable: "+it.Reason)
					}
					if len(tags) > 0 {
						fmt.Fprintf(a.Stdout, "%s\t%s\n", it.Name, strings.Join(tags, "\t"))
					} else {
						fmt.Fprintln(a.Stdout, it.Name)
					}
				}
				return nil
			}),
		},
		&cobra.Command{
			Use:   "list <postgres@version>",
			Short: "List extensions installed on a runtime",
			Args:  cobra.ExactArgs(1),
			RunE: withRef(func(cmd *cobra.Command, c Client, ref domain.RuntimeRef, _ []string) error {
				var out struct {
					Items []domain.InstalledExtension `json:"items"`
				}
				if err := c.Do(cmd.Context(), "GET", extBasePath(ref), nil, &out); err != nil {
					return err
				}
				if a.output == "json" {
					return a.printJSON(out.Items)
				}
				for _, ext := range out.Items {
					if ext.Version != "" {
						fmt.Fprintf(a.Stdout, "%s\t%s\n", ext.Name, ext.Version)
					} else {
						fmt.Fprintln(a.Stdout, ext.Name)
					}
				}
				return nil
			}),
		},
		&cobra.Command{
			Use:   "install <postgres@version> <extension>",
			Short: "Install a PostgreSQL extension onto a runtime (cluster-wide in a cluster)",
			Args:  cobra.ExactArgs(2),
			RunE: withRef(func(cmd *cobra.Command, c Client, ref domain.RuntimeRef, rest []string) error {
				extName := rest[0]
				op, err := a.startOp(cmd.Context(), c, "POST", extBasePath(ref), map[string]any{"extension": extName}, false)
				if err != nil {
					return err
				}
				if op.State == "failed" {
					return a.reportRuntimeInstallFailure(op)
				}
				var res domain.RuntimeInstallResult
				hasRes := len(op.Result) > 0 && json.Unmarshal(op.Result, &res) == nil
				if a.output == "json" {
					if hasRes {
						return a.printJSON(res)
					}
					return a.printJSON(domain.RuntimeInstallResult{Runtime: ref, Extension: extName, Status: "installed"})
				}
				fmt.Fprintf(a.Stdout, "installed %s on %s\n", extName, ref)
				if hasRes && len(res.RestartRequired) > 0 {
					fmt.Fprintf(a.Stderr, "restart required for shared_preload_libraries (%s): %s\n",
						strings.Join(res.Preload, ", "), strings.Join(res.RestartRequired, ", "))
				}
				return nil
			}),
		},
		&cobra.Command{
			Use:   "remove <postgres@version> <extension>",
			Short: "Remove a PostgreSQL extension from a runtime if nothing uses it",
			Args:  cobra.ExactArgs(2),
			RunE: withRef(func(cmd *cobra.Command, c Client, ref domain.RuntimeRef, rest []string) error {
				extName := rest[0]
				if err := c.Do(cmd.Context(), "DELETE", extBasePath(ref)+"/"+url.PathEscape(extName), nil, nil); err != nil {
					return err
				}
				fmt.Fprintf(a.Stdout, "removed %s from %s\n", extName, ref)
				return nil
			}),
		},
	)
	return cmd
}
