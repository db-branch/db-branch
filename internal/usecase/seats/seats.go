// Package seats counts the people who use a cluster's paid modules: those who
// signed in to the console during the last domain.SeatDays days. It refuses
// a new person once the licence's seats are used, and never turns away
// someone who is already counted (see docs/license-seats.md).
package seats

import (
	"context"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

// Service keeps and reads the ledger. A nil Paid means no paid module (so
// nothing is counted or limited).
type Service struct {
	Store domain.SeatStore
	Clock func() time.Time
	// Limit is how many people the licence allows (0: no limit).
	Limit func(ctx context.Context) int
	// Paid reports whether a paid module is loaded. Without one the core is
	// as it always was: nobody is counted.
	Paid func(ctx context.Context) bool
}

// Usage is how many people are counted against what the licence allows.
type Usage struct {
	// Enabled: a paid module is loaded, so people are counted. When false the
	// other fields are zero.
	Enabled bool `json:"enabled"`
	Used    int  `json:"used"`
	// Limit is the seats the licence allows; 0 is no limit.
	Limit      int `json:"limit"`
	WindowDays int `json:"window_days"`
	// Over: more people are counted than the licence allows.
	Over bool `json:"over"`
}

func (s *Service) enabled(ctx context.Context) bool { return s.Paid != nil && s.Paid(ctx) }

// counted: the built-in admin, service tokens, anonymous, and local callers are never counted.
func counted(id string) bool {
	return id != "" && id != domain.AdminUserID && id != "anonymous" && id != "local" && !strings.HasPrefix(id, "token:")
}

func (s *Service) active(ctx context.Context) (map[string]bool, error) {
	seats, err := s.Store.Seats(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, id := range domain.ActiveSeats(seats, s.Clock(), domain.SeatDays) {
		out[id] = true
	}
	return out, nil
}

// Usage reports how many people are counted.
func (s *Service) Usage(ctx context.Context) (Usage, error) {
	if !s.enabled(ctx) {
		return Usage{}, nil
	}
	active, err := s.active(ctx)
	if err != nil {
		return Usage{}, err
	}
	u := Usage{Enabled: true, Used: len(active), Limit: s.Limit(ctx), WindowDays: domain.SeatDays}
	u.Over = u.Limit > 0 && u.Used > u.Limit
	return u, nil
}

// AdmitLogin says whether id may sign in. Only a person who is not counted
// yet, when the seats are used up, is refused. When the ledger cannot be
// read the person is let in: a failing store never locks anyone out.
func (s *Service) AdmitLogin(ctx context.Context, id string) error {
	if !counted(id) || !s.enabled(ctx) {
		return nil
	}
	limit := s.Limit(ctx)
	if limit <= 0 {
		return nil
	}
	active, err := s.active(ctx)
	if err != nil || active[id] || len(active) < limit {
		return nil
	}
	return &domain.SeatLimitError{Used: len(active), Limit: limit}
}

// AdmitNewUser says whether an account for email may be added: not when the
// seats are used up, unless that person is counted already (an account that
// was deleted and is created again, or a module syncing its users into the
// core): the account is new, the seat is not.
func (s *Service) AdmitNewUser(ctx context.Context, email string) error {
	if !s.enabled(ctx) {
		return nil
	}
	limit := s.Limit(ctx)
	if limit <= 0 {
		return nil
	}
	active, err := s.active(ctx)
	if err != nil || active[domain.UserIDForEmail(email)] || len(active) < limit {
		return nil
	}
	return &domain.SeatLimitError{Used: len(active), Limit: limit}
}

// Release takes id out of the ledger: the person was deleted or disabled and
// no longer counts. Without a paid module nothing is kept, so nothing is done.
func (s *Service) Release(ctx context.Context, id string) error {
	if !counted(id) || !s.enabled(ctx) {
		return nil
	}
	return s.Store.ReleaseSeat(ctx, id)
}

// RecordLogin notes that id signed in today, once a day per person. The
// caller only logs a failure: the sign-in has happened.
func (s *Service) RecordLogin(ctx context.Context, id string) error {
	if !counted(id) || !s.enabled(ctx) {
		return nil
	}
	today := domain.SeatDay(s.Clock())
	if seats, err := s.Store.Seats(ctx); err == nil {
		if last, ok := seats[id]; ok && last.Format(domain.SeatDayLayout) >= today {
			return nil
		}
	}
	return s.Store.TouchSeat(ctx, id, s.Clock())
}
