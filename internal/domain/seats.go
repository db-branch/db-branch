package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ProtocolSeats is the cluster protocol from which the ledger of people who
// signed in (touch_seat) is replicated via Raft. Until every node speaks it
// nothing is written, so an older node never meets the command.
const ProtocolSeats = 37

// SeatDays is the window that counts a person: those who signed in during
// the last SeatDays days (today and the 29 days before it).
const SeatDays = 30

// SeatRetentionDays is how long the ledger keeps a row: the state machine
// drops a person whose last day is older than this when it records another.
const SeatRetentionDays = 90

// SeatScope is the settings scope that holds the ledger (person id → last
// sign-in day, "2006-01-02", UTC). It starts with an underscore, so no module or user can have it and the settings API never
// reaches it. An older node keeps the scope as plain settings.
const SeatScope = "_seats"

// SeatDayLayout is the layout of a day in the ledger.
const SeatDayLayout = "2006-01-02"

// SeatStore is the ledger of the people who signed in to the console, kept
// for the whole cluster.
type SeatStore interface {
	// TouchSeat records that id signed in on the day of at (UTC). A day
	// earlier than the one recorded is ignored.
	TouchSeat(ctx context.Context, id string, at time.Time) error
	// Seats is every person's last sign-in day (midnight UTC).
	Seats(ctx context.Context) (map[string]time.Time, error)
	// ReleaseSeat removes id from the ledger (a person who is deleted or
	// disabled no longer counts). Unknown ids are not an error.
	ReleaseSeat(ctx context.Context, id string) error
}

// SeatDay is the ledger's day of t.
func SeatDay(t time.Time) string { return t.UTC().Format(SeatDayLayout) }

// SeatsIn reads the ledger from the settings of SeatScope; a row that is not
// a day is left out.
func SeatsIn(v map[string]string) map[string]time.Time {
	out := make(map[string]time.Time, len(v))
	for id, d := range v {
		if t, err := time.Parse(SeatDayLayout, d); err == nil && id != "" {
			out[id] = t
		}
	}
	return out
}

// ActiveSeats are the people who signed in during the last days days
// (counting today) at now. A day after today (another node's clock ran
// ahead) counts.
func ActiveSeats(seats map[string]time.Time, now time.Time, days int) []string {
	first := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -(days - 1))
	var out []string
	for id, d := range seats {
		if !d.Before(first) {
			out = append(out, id)
		}
	}
	return out
}

// SeatLimitError says a new person would exceed the licence's seats. It is
// refused only for a new person: nobody who signed in during the window is
// ever turned away.
type SeatLimitError struct{ Used, Limit int }

func (e *SeatLimitError) Error() string {
	return fmt.Sprintf("seat limit reached: %d of %d people have signed in during the last %d days; "+
		"a licence with more seats (Team: 20, Business: no limit) adds people, or wait until someone drops out of the %d-day window", e.Used, e.Limit, SeatDays, SeatDays)
}

// ErrSeatLimit matches a *SeatLimitError (errors.Is).
var ErrSeatLimit = errors.New("seat limit reached")

// Is lets errors.Is(err, ErrSeatLimit) match.
func (e *SeatLimitError) Is(target error) bool { return target == ErrSeatLimit }
