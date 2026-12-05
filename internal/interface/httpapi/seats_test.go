package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/seats"
	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/license"
)

// peopleAuth signs in anyone whose password is "pw" under the name given
// (what a module such as auth does for its users).
type peopleAuth struct{}

func (peopleAuth) Authenticate(_ context.Context, c ext.Credentials) (ext.Principal, error) {
	if c.Username == "admin" || c.Password != "pw" {
		return ext.Principal{}, ext.ErrUnauthenticated
	}
	return ext.Principal{ID: c.Username, Name: c.Username}, nil
}

type fakeSeatLedger struct {
	seatsUsed []string
	recorded  []string
	admitErr  error
	usage     seats.Usage
	usageErr  error
}

func (l *fakeSeatLedger) AdmitLogin(_ context.Context, id string) error {
	if l.admitErr != nil && id == "newcomer" {
		return l.admitErr
	}
	return nil
}
func (l *fakeSeatLedger) RecordLogin(_ context.Context, id string) error {
	l.recorded = append(l.recorded, id)
	return nil
}
func (l *fakeSeatLedger) Usage(context.Context) (seats.Usage, error) { return l.usage, l.usageErr }

func TestLogin_席が埋まっていても数えられている人は入れ新しい人だけ理由つきで断る(t *testing.T) {
	f := newFixture(t)
	f.srv.Ext = ext.Module{Authenticator: peopleAuth{}}
	ledger := &fakeSeatLedger{admitErr: &domain.SeatLimitError{Used: 5, Limit: 5}}
	f.srv.Seats = ledger
	h := f.srv.Handler(false)

	if resp, body := adminLogin(t, h, "alice", "pw"); resp.StatusCode != 200 {
		t.Fatalf("a counted person: %d %v", resp.StatusCode, body)
	}
	resp, body := adminLogin(t, h, "newcomer", "pw")
	if resp.StatusCode != http.StatusForbidden || errCode(body) != "seat_limit" {
		t.Fatalf("a new person over the limit: %d %v", resp.StatusCode, body)
	}
	if resp, _ := adminLogin(t, h, "admin", "correct horse battery"); resp.StatusCode != 200 {
		t.Errorf("the built-in admin always signs in: %d", resp.StatusCode)
	}
	if len(ledger.recorded) != 2 || ledger.recorded[0] != "alice" || ledger.recorded[1] != "admin" {
		t.Errorf("recorded = %v (the refused person is not recorded)", ledger.recorded)
	}
}

func TestLogin_席の台帳がなくても今までどおり入れる(t *testing.T) {
	f := newFixture(t)
	f.srv.Ext = ext.Module{Authenticator: peopleAuth{}}
	if resp, body := adminLogin(t, f.srv.Handler(false), "alice", "pw"); resp.StatusCode != 200 {
		t.Fatalf("no ledger: %d %v", resp.StatusCode, body)
	}
}

func TestLicense_人数と上限を返す(t *testing.T) {
	f := newFixture(t)
	f.srv.Licensing = &fakeLicensing{}
	_, body := f.do(t, "GET", "/v1/license", nil)
	if body["seats"] != nil {
		t.Errorf("no ledger: %v", body)
	}
	f.srv.Seats = &fakeSeatLedger{usage: seats.Usage{Enabled: true, Used: 6, Limit: 5, WindowDays: 30, Over: true}}
	_, body = f.do(t, "GET", "/v1/license", nil)
	got, _ := body["seats"].(map[string]any)
	if got["used"] != float64(6) || got["limit"] != float64(5) || got["over"] != true || got["window_days"] != float64(30) {
		t.Errorf("seats = %v", body["seats"])
	}
	f.srv.Seats = &fakeSeatLedger{usage: seats.Usage{}}
	if _, body = f.do(t, "GET", "/v1/license", nil); body["seats"] != nil {
		t.Errorf("no paid module: %v", body["seats"])
	}
	f.srv.Seats = &fakeSeatLedger{usageErr: errors.New("raft down")}
	if resp, body := f.do(t, "GET", "/v1/license", nil); resp.StatusCode != 200 || body["seats"] != nil {
		t.Errorf("a failing ledger does not fail the licence: %d %v", resp.StatusCode, body)
	}
}

func TestLicense_キーなしはFreeとして5人まで(t *testing.T) {
	f := newFixture(t)
	f.srv.Licensing = &fakeLicensing{free: true}
	_, body := f.do(t, "GET", "/v1/license", nil)
	rep, _ := body["report"].(map[string]any)
	if body["configured"] != false || rep == nil || rep["free"] != true {
		t.Fatalf("free: %v", body)
	}
	if rep["license"].(map[string]any)["plan"] != license.PlanFree {
		t.Errorf("plan: %v", rep["license"])
	}
}
