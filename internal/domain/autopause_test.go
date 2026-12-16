package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestParseIdlePause_継承と無効と正の期間を正しく解釈し不正値は拒否する(t *testing.T) {
	for _, raw := range []string{"", "inherit", "  INHERIT "} {
		got, err := domain.ParseIdlePause(raw)
		if err != nil || got != nil {
			t.Errorf("ParseIdlePause(%q) = (%v, %v), want (nil, nil)", raw, got, err)
		}
	}
	for _, raw := range []string{"off", "OFF", "0", "0s", "0m"} {
		got, err := domain.ParseIdlePause(raw)
		if err != nil || got == nil || *got != 0 {
			t.Errorf("ParseIdlePause(%q) = (%v, %v), want (&0, nil)", raw, got, err)
		}
	}
	got, err := domain.ParseIdlePause(" 2h30m ")
	if err != nil || got == nil || *got != 150*time.Minute {
		t.Errorf("ParseIdlePause(\" 2h30m \") = (%v, %v), want (2h30m, nil)", got, err)
	}
	for _, raw := range []string{"-5m", "forever", "10"} {
		if _, err := domain.ParseIdlePause(raw); !errors.Is(err, domain.ErrInvalidIdlePause) {
			t.Errorf("ParseIdlePause(%q) err = %v, want ErrInvalidIdlePause", raw, err)
		}
	}
}

func TestFormatAndCloneIdlePause(t *testing.T) {
	if got := domain.FormatIdlePause(nil); got != "" {
		t.Errorf("FormatIdlePause(nil) = %q, want empty", got)
	}
	zero := time.Duration(0)
	if got := domain.FormatIdlePause(&zero); got != "off" {
		t.Errorf("FormatIdlePause(0) = %q, want off", got)
	}
	d := 30 * time.Minute
	if got := domain.FormatIdlePause(&d); got != "30m0s" {
		t.Errorf("FormatIdlePause(30m) = %q, want 30m0s", got)
	}
	if cp := domain.CloneIdlePause(nil); cp != nil {
		t.Errorf("CloneIdlePause(nil) = %v, want nil", cp)
	}
	cp := domain.CloneIdlePause(&d)
	*cp = time.Hour
	if d != 30*time.Minute {
		t.Errorf("CloneIdlePause mutated original: %v", d)
	}
}

func TestEffectiveIdlePause_ブランチがベースと全体設定を上書きしoffで無効化できる(t *testing.T) {
	off := time.Duration(0)
	baseDur := 2 * time.Hour
	branchDur := 15 * time.Minute

	cases := []struct {
		name    string
		cluster time.Duration
		base    *time.Duration
		branch  *time.Duration
		want    time.Duration
	}{
		{"all unset (disabled)", 0, nil, nil, 0},
		{"cluster default applies", 30 * time.Minute, nil, nil, 30 * time.Minute},
		{"base overrides cluster", 30 * time.Minute, &baseDur, nil, 2 * time.Hour},
		{"base off disables cluster", 30 * time.Minute, &off, nil, 0},
		{"branch overrides base and cluster", 30 * time.Minute, &baseDur, &branchDur, 15 * time.Minute},
		{"branch enables even when cluster and base are off", 0, &off, &branchDur, 15 * time.Minute},
		{"branch off disables base and cluster", 30 * time.Minute, &baseDur, &off, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.EffectiveIdlePause(tc.cluster, tc.base, tc.branch); got != tc.want {
				t.Errorf("EffectiveIdlePause = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProtocolAutoPause_番号がTunnelRevocationより大きい(t *testing.T) {
	if domain.ProtocolAutoPause <= domain.ProtocolTunnelRevocation {
		t.Errorf("ProtocolAutoPause (%d) must exceed ProtocolTunnelRevocation (%d)", domain.ProtocolAutoPause, domain.ProtocolTunnelRevocation)
	}
	if domain.PausedReasonIdle != "idle" {
		t.Errorf("PausedReasonIdle = %q, want idle", domain.PausedReasonIdle)
	}
}
