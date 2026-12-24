package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ProtocolAutoPause is the cluster protocol from which auto-pause settings
// (Base.IdlePause, Branch.IdlePause, Branch.PausedReason, Branch.LastConnectedAt,
// and set_base_idle_pause) are understood by every cluster node.
const ProtocolAutoPause = 41

// PausedReasonIdle is recorded on Branch.PausedReason when a branch is paused
// automatically because it stayed idle beyond its configured idle timeout.
const PausedReasonIdle = "idle"

const (
	// DefaultWakeTimeout bounds how long wake=true waits for a paused branch to start.
	DefaultWakeTimeout = 120 * time.Second
	// MaxWakeTimeout caps caller-supplied wake_timeout values.
	MaxWakeTimeout = 5 * time.Minute
)

// ErrInvalidIdlePause is returned when an idle-pause setting is malformed or negative.
var ErrInvalidIdlePause = errors.New("invalid idle pause")

// ParseIdlePause parses an idle-pause override value: "" or "inherit" returns nil
// (inherit parent/cluster setting), "off" or "0"/"0s" returns a pointer to 0
// (explicitly disabled), and a positive duration returns that duration.
func ParseIdlePause(raw string) (*time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "inherit") {
		return nil, nil
	}
	if strings.EqualFold(s, "off") {
		var zero time.Duration
		return &zero, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %q (use a positive duration such as 30m, off, or inherit)", ErrInvalidIdlePause, raw)
	}
	if d < 0 {
		return nil, fmt.Errorf("%w: %q must not be negative", ErrInvalidIdlePause, raw)
	}
	if d == 0 {
		var zero time.Duration
		return &zero, nil
	}
	return &d, nil
}

// FormatIdlePause formats a *time.Duration override for API/CLI display.
// nil returns "", 0 returns "off", and positive values return d.String().
func FormatIdlePause(d *time.Duration) string {
	if d == nil {
		return ""
	}
	if *d <= 0 {
		return "off"
	}
	return d.String()
}

// CloneIdlePause returns an independent copy of d (or nil).
func CloneIdlePause(d *time.Duration) *time.Duration {
	if d == nil {
		return nil
	}
	cp := *d
	return &cp
}

// EffectiveIdlePause resolves the idle timeout in force for a branch from the
// cluster default, base override, and branch override. 0 means disabled.
func EffectiveIdlePause(clusterDefault time.Duration, baseIdle, branchIdle *time.Duration) time.Duration {
	if branchIdle != nil {
		if *branchIdle <= 0 {
			return 0
		}
		return *branchIdle
	}
	if baseIdle != nil {
		if *baseIdle <= 0 {
			return 0
		}
		return *baseIdle
	}
	if clusterDefault <= 0 {
		return 0
	}
	return clusterDefault
}

// ConnectionCounter is an optional DBServer capability that counts active
// external client connections (excluding db-branch's own management sessions,
// replication connections, and internal background workers).
type ConnectionCounter interface {
	ActiveClientConnections(ctx context.Context, s Server) (int, error)
}
