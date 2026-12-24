package cli

import (
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

func addWakeTimeoutFlag(cmd *cobra.Command, dst *time.Duration) {
	cmd.Flags().DurationVar(dst, "wake-timeout", domain.DefaultWakeTimeout, "max time to wait when waking a paused branch")
}

func validateWakeTimeout(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("invalid --wake-timeout %s: must be positive", d)
	}
	if d > domain.MaxWakeTimeout {
		return fmt.Errorf("invalid --wake-timeout %s: must not exceed %s", d, domain.MaxWakeTimeout)
	}
	return nil
}

func appendWakeQuery(basePath string, q url.Values, wake bool, timeout time.Duration) string {
	if q == nil {
		q = url.Values{}
	}
	if wake {
		q.Set("wake", "true")
		q.Set("wake_timeout", timeout.String())
	}
	if enc := q.Encode(); enc != "" {
		return basePath + "?" + enc
	}
	return basePath
}
