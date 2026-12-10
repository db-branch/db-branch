package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

const maxConfigFileBytes = 256 * 1024

type configViewResponse struct {
	Engine         domain.Engine        `json:"engine,omitempty"`
	Runtime        string               `json:"runtime,omitempty"`
	EngineOverride string               `json:"engine_override,omitempty"`
	BaseOverride   string               `json:"base_override,omitempty"`
	Effective      []domain.ConfigEntry `json:"effective"`
	Warnings       []string             `json:"warnings,omitempty"`
	Notice         string               `json:"notice,omitempty"`
}

func (a *App) configCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show and change database configuration overrides",
	}
	cmd.AddCommand(a.configEngineCommand())
	return cmd
}

func (a *App) configEngineCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "engine",
		Short: "Show and change cluster-wide per-engine default configuration overrides",
	}
	show := &cobra.Command{
		Use:   "show <engine>",
		Short: "Show the cluster-wide default config override for an engine (mysql, mariadb, postgres)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, key, err := parseOverrideEngine(args[0])
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			val, err := fetchEngineSetting(cmd, c, key)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(map[string]string{
					"engine": string(eng),
					"key":    key,
					"value":  val,
				})
			}
			if strings.TrimSpace(val) == "" {
				fmt.Fprintln(a.Stdout, "(none)")
				return nil
			}
			fmt.Fprintln(a.Stdout, strings.TrimRight(val, "\r\n"))
			return nil
		},
	}

	var file string
	var clear bool
	set := &cobra.Command{
		Use:   "set <engine> (--file <path|-> | --clear)",
		Short: "Set or clear the cluster-wide default config override for an engine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, key, err := parseOverrideEngine(args[0])
			if err != nil {
				return err
			}
			content, err := a.readConfigInput(file, clear)
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			var out struct {
				Scope    string   `json:"scope"`
				Notice   string   `json:"notice,omitempty"`
				Warnings []string `json:"warnings,omitempty"`
			}
			body := map[string]any{"values": map[string]string{key: content}}
			if err := c.Do(cmd.Context(), "PUT", "/v1/settings/core", body, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(out)
			}
			a.printConfigOutcome(out.Notice, out.Warnings, "Engine default configuration updated.")
			return nil
		},
	}
	set.Flags().StringVar(&file, "file", "", "read override lines from file path (or - for standard input)")
	set.Flags().BoolVar(&clear, "clear", false, "clear the override")
	cmd.AddCommand(show, set)
	return cmd
}

func (a *App) baseConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show and change a base's config override",
	}
	show := &cobra.Command{
		Use:   "show <base>",
		Short: "Show a base's config override and effective configuration",
		Args:  cobra.ExactArgs(1),
		RunE: a.exactNamed(func(cmd *cobra.Command, c Client, n domain.Name) error {
			var out configViewResponse
			if err := c.Do(cmd.Context(), "GET", "/v1/bases/"+n.String()+"/config", nil, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(out)
			}
			return a.printEffectiveConfig(out, true)
		}),
	}

	var file string
	var clear bool
	set := &cobra.Command{
		Use:   "set <base> (--file <path|-> | --clear)",
		Short: "Set or clear a base's config override",
		Args:  cobra.ExactArgs(1),
		RunE: a.exactNamed(func(cmd *cobra.Command, c Client, n domain.Name) error {
			content, err := a.readConfigInput(file, clear)
			if err != nil {
				return err
			}
			var out configViewResponse
			body := map[string]any{"config_override": content}
			if err := c.Do(cmd.Context(), "PUT", "/v1/bases/"+n.String()+"/config", body, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(out)
			}
			a.printConfigOutcome(out.Notice, out.Warnings, "Base configuration updated.")
			return nil
		}),
	}
	set.Flags().StringVar(&file, "file", "", "read override lines from file path (or - for standard input)")
	set.Flags().BoolVar(&clear, "clear", false, "clear the base config override")
	cmd.AddCommand(show, set)
	return cmd
}

func (a *App) branchConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show a branch's effective configuration",
	}
	show := &cobra.Command{
		Use:   "show <branch>",
		Short: "Show a branch's effective configuration and layer provenance",
		Args:  cobra.ExactArgs(1),
		RunE: a.named(func(cmd *cobra.Command, c Client, n domain.Name) error {
			var out configViewResponse
			if err := c.Do(cmd.Context(), "GET", "/v1/branches/"+n.String()+"/config", nil, &out); err != nil {
				return err
			}
			if a.output == "json" {
				return a.printJSON(out)
			}
			return a.printEffectiveConfig(out, false)
		}),
	}
	cmd.AddCommand(show)
	return cmd
}

func parseOverrideEngine(raw string) (domain.Engine, string, error) {
	eng := domain.Engine(strings.ToLower(strings.TrimSpace(raw)))
	key, ok := domain.ConfigSettingKey(eng)
	if !ok {
		return "", "", fmt.Errorf("unsupported engine %q: use mysql, mariadb, or postgres", raw)
	}
	return eng, key, nil
}

func fetchEngineSetting(cmd *cobra.Command, c Client, key string) (string, error) {
	var out struct {
		Items []struct {
			Scope    string `json:"scope"`
			Settings []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"settings"`
		} `json:"items"`
	}
	if err := c.Do(cmd.Context(), "GET", "/v1/settings", nil, &out); err != nil {
		return "", err
	}
	for _, sc := range out.Items {
		if sc.Scope != "core" {
			continue
		}
		for _, s := range sc.Settings {
			if s.Key == key {
				return s.Value, nil
			}
		}
	}
	return "", nil
}

func (a *App) readConfigInput(file string, clear bool) (string, error) {
	switch {
	case file != "" && clear:
		return "", errors.New("specify either --file or --clear, not both")
	case clear:
		return "", nil
	case file == "":
		return "", errors.New("specify --file <path|-> or --clear")
	case file == "-":
		if a.Stdin == nil {
			return "", errors.New("standard input is not available")
		}
		return readBoundedConfig(a.Stdin)
	default:
		f, err := os.Open(file)
		if err != nil {
			return "", err
		}
		defer f.Close()
		return readBoundedConfig(f)
	}
}

func readBoundedConfig(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxConfigFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxConfigFileBytes {
		return "", fmt.Errorf("config override exceeds %d bytes", maxConfigFileBytes)
	}
	return string(b), nil
}

func (a *App) printConfigOutcome(notice string, warnings []string, fallback string) {
	for _, w := range warnings {
		fmt.Fprintf(a.Stderr, "Warning: %s\n", w)
	}
	if notice != "" {
		fmt.Fprintln(a.Stdout, notice)
		return
	}
	fmt.Fprintln(a.Stdout, fallback)
}

func (a *App) printEffectiveConfig(out configViewResponse, showOverride bool) error {
	for _, w := range out.Warnings {
		fmt.Fprintf(a.Stderr, "Warning: %s\n", w)
	}
	if showOverride {
		fmt.Fprintln(a.Stdout, "Base override:")
		if strings.TrimSpace(out.BaseOverride) == "" {
			fmt.Fprintln(a.Stdout, "  (none)")
		} else {
			for _, line := range strings.Split(strings.TrimRight(out.BaseOverride, "\r\n"), "\n") {
				fmt.Fprintf(a.Stdout, "  %s\n", line)
			}
		}
		fmt.Fprintln(a.Stdout)
	}
	if len(out.Effective) == 0 {
		fmt.Fprintln(a.Stdout, "(no effective entries)")
		return nil
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tVALUE\tLAYER\tLINE")
	for _, e := range out.Effective {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Key, e.Value, e.Layer, e.Line)
	}
	return tw.Flush()
}
