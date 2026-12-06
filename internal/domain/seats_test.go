package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestSeatsIn_台帳の日付を読み壊れた行は読み飛ばす(t *testing.T) {
	got := domain.SeatsIn(map[string]string{"alice": "2026-12-01", "bob": "not-a-date", "": "2026-12-01"})
	if len(got) != 1 || !got["alice"].Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("SeatsIn = %v", got)
	}
}

func TestSeatDay_日付は協定世界時の日に丸める(t *testing.T) {
	jst := time.FixedZone("JST", 9*3600)
	if got := domain.SeatDay(time.Date(2026, 12, 2, 5, 0, 0, 0, jst)); got != "2026-12-01" {
		t.Errorf("SeatDay = %s, want 2026-12-01 (UTC)", got)
	}
}

func TestActiveSeats_30日の境目(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	day := func(back int) time.Time { return time.Date(2026, 12, 5-back, 0, 0, 0, 0, time.UTC) }
	seats := map[string]time.Time{
		"today":  day(0),
		"d29":    day(29),
		"d30":    day(30),
		"d31":    day(31),
		"future": day(-1), // a clock that ran ahead on another node
	}
	got := domain.ActiveSeats(seats, now, domain.SeatDays)
	want := map[string]bool{"today": true, "d29": true, "future": true}
	if len(got) != len(want) {
		t.Fatalf("active = %v, want %v", got, want)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("%s should not count", id)
		}
	}
}

func TestProtocolSeats_プロトコル37が予約されている(t *testing.T) {
	if domain.ProtocolSeats != 37 {
		t.Fatalf("ProtocolSeats = %d, want 37", domain.ProtocolSeats)
	}
}

func TestSeatLimitError_TeamとBusinessの両方を案内する(t *testing.T) {
	msg := (&domain.SeatLimitError{Used: 5, Limit: 5}).Error()
	if !strings.Contains(msg, "Team") || !strings.Contains(msg, "Business") {
		t.Fatalf("SeatLimitError = %q", msg)
	}
}
