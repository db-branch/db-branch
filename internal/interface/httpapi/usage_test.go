package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/pkg/ext"
)

type usageCapableBranches struct {
	*fakeBranches
	report   domain.UsageReport
	repErr   error
	warnings []domain.QuotaWarning
	checkErr error
	lastTeam string
}

func (u *usageCapableBranches) UsageReport(context.Context) (domain.UsageReport, error) {
	return u.report, u.repErr
}

func (u *usageCapableBranches) CheckDiskQuota(_ context.Context, _, _ string, _ string) ([]domain.QuotaWarning, error) {
	return u.warnings, u.checkErr
}

func (u *usageCapableBranches) CreateBranch(ctx context.Context, r dbbranch.CreateBranchRequest, rep dbbranch.Reporter) (domain.Branch, error) {
	u.lastTeam = r.OwnerTeam
	return u.fakeBranches.CreateBranch(ctx, r, rep)
}

func (u *usageCapableBranches) ForkBranch(ctx context.Context, r dbbranch.ForkBranchRequest, rep dbbranch.Reporter) (domain.Branch, error) {
	u.lastTeam = r.OwnerTeam
	return u.fakeBranches.ForkBranch(ctx, r, rep)
}

type recordingAuditSink struct {
	events []ext.Event
}

func (s *recordingAuditSink) Record(_ context.Context, e ext.Event) error {
	s.events = append(s.events, e)
	return nil
}

func TestUsageAPI_adminは全体を見られ一般ユーザーは自分の分と自チームだけ見られる(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	uf := &usageCapableBranches{
		fakeBranches: f.branches,
		report: domain.UsageReport{
			CollectedAt: now,
			WarnPercent: 80,
			Branches: []domain.BranchDiskUsage{
				{Name: "b-alice", Base: "prod", Node: "n1", Owner: "user:alice@example.com", OwnerName: "Alice", Team: "payments", WrittenBytes: 8 << 30, TotalBytes: 8 << 30, LimitBytes: 10 << 30, UsagePercent: 80, Status: domain.QuotaStatusWarning, CreatedAt: now.Add(-10 * 24 * time.Hour), LastAccessedAt: now.Add(-9 * 24 * time.Hour)},
				{Name: "b-bob", Base: "prod", Node: "n2", Owner: "user:bob@example.com", OwnerName: "Bob", Team: "core", WrittenBytes: 2 << 30, TotalBytes: 2 << 30, Status: domain.QuotaStatusOK, CreatedAt: now.Add(-2 * time.Hour), LastAccessedAt: now.Add(-time.Hour)},
			},
			Users: []domain.UserDiskUsage{
				{User: "user:alice@example.com", DisplayName: "Alice", Team: "payments", BranchCount: 1, WrittenBytes: 8 << 30, TotalBytes: 8 << 30, LimitBytes: 10 << 30, UsagePercent: 80, Status: domain.QuotaStatusWarning},
				{User: "user:bob@example.com", DisplayName: "Bob", Team: "core", BranchCount: 1, WrittenBytes: 2 << 30, TotalBytes: 2 << 30, Status: domain.QuotaStatusOK},
			},
			Teams: []domain.TeamDiskUsage{
				{Team: "payments", BranchCount: 1, WrittenBytes: 8 << 30, TotalBytes: 8 << 30, LimitBytes: 20 << 30, UsagePercent: 40, Status: domain.QuotaStatusOK},
				{Team: "core", BranchCount: 1, WrittenBytes: 2 << 30, TotalBytes: 2 << 30, Status: domain.QuotaStatusOK},
			},
			Bases: []domain.BaseDiskUsage{
				{Name: "prod", NodeCount: 2, WrittenBytes: 30 << 30, TotalBytes: 30 << 30, CreatedAt: now.Add(-30 * 24 * time.Hour)},
			},
			Warnings: []domain.QuotaWarning{
				{Scope: "branch", Subject: "b-alice", Status: domain.QuotaStatusWarning, UsedBytes: 8 << 30, LimitBytes: 10 << 30, UsagePercent: 80},
				{Scope: "user", Subject: "user:alice@example.com", Status: domain.QuotaStatusWarning, UsedBytes: 8 << 30, LimitBytes: 10 << 30, UsagePercent: 80},
			},
			CleanupCandidates: []domain.CleanupCandidate{
				{Name: "b-alice", Base: "prod", Node: "n1", Owner: "user:alice@example.com", Team: "payments", TotalBytes: 8 << 30, LastAccessedAt: now.Add(-9 * 24 * time.Hour), IdleDays: 9},
			},
		},
	}
	f.branches.branches["b-alice"] = domain.Branch{Name: name("b-alice"), Base: name("prod"), Owner: "user:alice@example.com", OwnerTeam: "payments"}
	f.branches.branches["b-bob"] = domain.Branch{Name: name("b-bob"), Base: name("prod"), Owner: "user:bob@example.com", OwnerTeam: "core"}
	f.srv.Branches = func() (httpapi.Branches, error) { return uf, nil }
	f.srv.TokenAuth = extFuncAuth(func(_ context.Context, c ext.Credentials) (ext.Principal, error) {
		if c.Token == "tok-alice" {
			return ext.Principal{ID: "user:alice@example.com", Name: "Alice", Roles: []string{"scope:" + domain.ScopeBranches, "team:payments"}}, nil
		}
		if c.Token == "tok-admin" {
			return ext.Principal{ID: "admin", Name: "admin", Roles: []string{"admin"}}, nil
		}
		return ext.Principal{}, ext.ErrUnauthenticated
	})

	// 1. 未認証 -> 401
	h := f.srv.Handler(false)
	req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	// 2. admin -> 全体 + Base + 警告ヘッダ
	reqAdm := httptest.NewRequest(http.MethodGet, "/v1/usage?by=branch&sort=name&order=asc", nil)
	reqAdm.Header.Set("Authorization", "Bearer tok-admin")
	recAdm := httptest.NewRecorder()
	h.ServeHTTP(recAdm, reqAdm)
	if recAdm.Code != http.StatusOK {
		t.Fatalf("admin status = %d: %s", recAdm.Code, recAdm.Body.String())
	}
	if warn := recAdm.Header().Get("X-Db-Branch-Quota-Warning"); !strings.Contains(warn, "b-alice") {
		t.Fatalf("expected X-Db-Branch-Quota-Warning header, got %q", warn)
	}
	var admOut domain.UsageReport
	if err := json.Unmarshal(recAdm.Body.Bytes(), &admOut); err != nil {
		t.Fatal(err)
	}
	if len(admOut.Branches) != 2 || len(admOut.Users) != 2 || len(admOut.Teams) != 2 || len(admOut.Bases) != 1 {
		t.Fatalf("admin report counts = br:%d u:%d t:%d base:%d", len(admOut.Branches), len(admOut.Users), len(admOut.Teams), len(admOut.Bases))
	}

	// 3. alice (developer) -> 自分の分と自チームのみ、Base なし
	reqDev := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	reqDev.Header.Set("Authorization", "Bearer tok-alice")
	recDev := httptest.NewRecorder()
	h.ServeHTTP(recDev, reqDev)
	if recDev.Code != http.StatusOK {
		t.Fatalf("dev status = %d: %s", recDev.Code, recDev.Body.String())
	}
	var devOut domain.UsageReport
	if err := json.Unmarshal(recDev.Body.Bytes(), &devOut); err != nil {
		t.Fatal(err)
	}
	if len(devOut.Branches) != 1 || devOut.Branches[0].Name != "b-alice" {
		t.Fatalf("dev branches = %+v", devOut.Branches)
	}
	if len(devOut.Users) != 1 || devOut.Users[0].User != "user:alice@example.com" {
		t.Fatalf("dev users = %+v", devOut.Users)
	}
	if len(devOut.Teams) != 1 || devOut.Teams[0].Team != "payments" {
		t.Fatalf("dev teams = %+v", devOut.Teams)
	}
	if len(devOut.Bases) != 0 {
		t.Fatalf("dev should not see bases: %+v", devOut.Bases)
	}
}

func TestCreateForkCheckpoint_クォータ超過は409で断り80パーセントでヘッダと監査を出す(t *testing.T) {
	f := newFixture(t)
	sink := &recordingAuditSink{}
	f.srv.Ext.AuditSink = sink
	touched := []string{}
	f.srv.TouchBranchAccess = func(name string) { touched = append(touched, name) }

	uf := &usageCapableBranches{fakeBranches: f.branches}
	f.branches.branches["b1"] = domain.Branch{Name: name("b1"), Base: name("prod"), Status: domain.BranchReady, Owner: "user:alice@example.com", OwnerTeam: "payments", Runtime: mysql84}
	f.srv.Branches = func() (httpapi.Branches, error) { return uf, nil }
	f.srv.TokenAuth = extFuncAuth(func(_ context.Context, c ext.Credentials) (ext.Principal, error) {
		if c.Token == "tok-alice" {
			return ext.Principal{ID: "user:alice@example.com", Name: "Alice", Roles: []string{"scope:" + domain.ScopeBranches, "team:payments"}}, nil
		}
		return ext.Principal{}, ext.ErrUnauthenticated
	})
	h := f.srv.Handler(false)

	// 1. 80% 警告あり -> 作成成功 + ヘッダ + quota.warning 監査イベント + OwnerTeam 引き継ぎ
	uf.warnings = []domain.QuotaWarning{{Scope: "user", Subject: "user:alice@example.com", Status: domain.QuotaStatusWarning, UsedBytes: 8 << 30, LimitBytes: 10 << 30, UsagePercent: 80}}
	req := httptest.NewRequest(http.MethodPost, "/v1/branches", strings.NewReader(`{"name":"b2","base":"prod"}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create with warning status = %d: %s", rec.Code, rec.Body.String())
	}
	if warn := rec.Header().Get("X-Db-Branch-Quota-Warning"); !strings.Contains(warn, "80.0%") {
		t.Fatalf("missing X-Db-Branch-Quota-Warning header: %q", warn)
	}
	var op map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &op)
	waitOp(t, f, fmt.Sprint(op["id"]))
	if uf.lastTeam != "payments" {
		t.Fatalf("lastTeam = %q, want payments", uf.lastTeam)
	}
	sawWarnAudit := false
	for _, ev := range sink.events {
		if ev.Action == "quota.warning" {
			sawWarnAudit = true
		}
	}
	if !sawWarnAudit {
		t.Fatalf("expected quota.warning audit event, got %+v", sink.events)
	}

	// 2. 100% 超過 -> 409 quota_exceeded (create, fork, checkpoint すべて)
	uf.warnings = nil
	uf.checkErr = fmt.Errorf("%w: user alice uses 10 GiB of 10 GiB limit", domain.ErrDiskQuotaExceeded)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/branches", `{"name":"b3","base":"prod"}`},
		{http.MethodPost, "/v1/branches/b1/fork", `{"name":"b1-fork"}`},
		{http.MethodPost, "/v1/branches/b1/checkpoints", `{"name":"cp1"}`},
	} {
		r2 := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r2.Header.Set("Authorization", "Bearer tok-alice")
		r2.Header.Set("Content-Type", "application/json")
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, r2)
		if w2.Code != http.StatusConflict {
			t.Fatalf("%s %s status = %d, want 409: %s", tc.method, tc.path, w2.Code, w2.Body.String())
		}
		var errEnv map[string]any
		_ = json.Unmarshal(w2.Body.Bytes(), &errEnv)
		if errCode(errEnv) != "quota_exceeded" {
			t.Fatalf("%s %s error code = %q, want quota_exceeded", tc.method, tc.path, errCode(errEnv))
		}
	}

	// 3. DSN アクセスで TouchBranchAccess が呼ばれる
	rDSN := httptest.NewRequest(http.MethodGet, "/v1/branches/b1/dsn", nil)
	rDSN.Header.Set("Authorization", "Bearer tok-alice")
	wDSN := httptest.NewRecorder()
	h.ServeHTTP(wDSN, rDSN)
	if wDSN.Code != http.StatusOK || len(touched) == 0 || touched[0] != "b1" {
		t.Fatalf("dsn status=%d touched=%v", wDSN.Code, touched)
	}

	// 4. PlaceBranch が ErrDiskQuotaExceeded を返した場合も quota.exceeded 監査イベントを記録する
	beforeEvents := len(sink.events)
	uf.checkErr = nil
	f.branches.placeErr = fmt.Errorf("%w: team payments quota reached", domain.ErrDiskQuotaExceeded)
	rPlace := httptest.NewRequest(http.MethodPost, "/v1/branches", strings.NewReader(`{"name":"b4","base":"prod"}`))
	rPlace.Header.Set("Authorization", "Bearer tok-alice")
	rPlace.Header.Set("Content-Type", "application/json")
	wPlace := httptest.NewRecorder()
	h.ServeHTTP(wPlace, rPlace)
	if wPlace.Code != http.StatusConflict {
		t.Fatalf("PlaceBranch quota error status = %d, want 409", wPlace.Code)
	}
	sawPlaceAudit := false
	for _, ev := range sink.events[beforeEvents:] {
		if ev.Action == "quota.exceeded" {
			sawPlaceAudit = true
		}
	}
	if !sawPlaceAudit {
		t.Fatalf("expected quota.exceeded audit event from PlaceBranch refusal, got %+v", sink.events[beforeEvents:])
	}
}

func TestUsageAPI_クエリフィルタとチェックポイント警告と未実装エラーを扱う(t *testing.T) {
	f := newFixture(t)
	hLocal := f.srv.Handler(true)

	// 1. Branches が UsageService を実装していない場合は 501 not_implemented
	req501 := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	rec501 := httptest.NewRecorder()
	hLocal.ServeHTTP(rec501, req501)
	if rec501.Code != http.StatusNotImplemented {
		t.Fatalf("without UsageService status = %d, want 501", rec501.Code)
	}

	// 2. stale_days, user, team, sort, order クエリフィルタ
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	uf := &usageCapableBranches{
		fakeBranches: f.branches,
		report: domain.UsageReport{
			CollectedAt: now,
			Branches: []domain.BranchDiskUsage{
				{Name: "b-old", Base: "prod", Node: "n1", Owner: "u1", OwnerName: "Alice", Team: "core", TotalBytes: 2 << 30, LastAccessedAt: now.Add(-10 * 24 * time.Hour)},
				{Name: "b-fresh", Base: "prod", Node: "n1", Owner: "u2", OwnerName: "Bob", Team: "data", TotalBytes: 1 << 30, LastAccessedAt: now.Add(-1 * 24 * time.Hour)},
				{Name: "b-zero", Base: "prod", Node: "n1", Owner: "u1", OwnerName: "Alice", Team: "core", TotalBytes: 0, LastAccessedAt: now.Add(-10 * 24 * time.Hour)},
			},
			Users: []domain.UserDiskUsage{
				{User: "u1", DisplayName: "Alice", Team: "core", TotalBytes: 2 << 30},
				{User: "u2", DisplayName: "Bob", Team: "data", TotalBytes: 1 << 30},
			},
			Teams: []domain.TeamDiskUsage{
				{Team: "core", TotalBytes: 2 << 30},
				{Team: "data", TotalBytes: 1 << 30},
			},
		},
	}
	f.branches.branches["b-old"] = domain.Branch{Name: name("b-old"), Base: name("prod"), Status: domain.BranchReady, Owner: "u1", Runtime: mysql84}
	f.srv.Branches = func() (httpapi.Branches, error) { return uf, nil }
	f.srv.PoolFree = func() uint64 { return 1 << 20 }

	reqFilter := httptest.NewRequest(http.MethodGet, "/v1/usage?by=team&stale_days=3&user=Alice&team=core&sort=created&order=asc", nil)
	recFilter := httptest.NewRecorder()
	hLocal.ServeHTTP(recFilter, reqFilter)
	if recFilter.Code != http.StatusOK {
		t.Fatalf("filtered status = %d: %s", recFilter.Code, recFilter.Body.String())
	}
	var out struct {
		domain.UsageReport
		By string `json:"by"`
	}
	if err := json.Unmarshal(recFilter.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.By != "team" || len(out.Branches) != 2 || len(out.Users) != 1 || len(out.Teams) != 1 {
		t.Fatalf("unexpected filtered report: by=%q branches=%d users=%d teams=%d", out.By, len(out.Branches), len(out.Users), len(out.Teams))
	}
	if len(out.CleanupCandidates) != 1 || out.CleanupCandidates[0].Name != "b-old" || out.CleanupCandidates[0].IdleDays != 10 {
		t.Fatalf("unexpected stale cleanup candidates: %+v", out.CleanupCandidates)
	}

	// stale_days で該当なしでも空配列になること
	reqNone := httptest.NewRequest(http.MethodGet, "/v1/usage?stale_days=99", nil)
	recNone := httptest.NewRecorder()
	hLocal.ServeHTTP(recNone, reqNone)
	if recNone.Code != http.StatusOK {
		t.Fatalf("stale none status = %d", recNone.Code)
	}

	// 3. admin による owner_team 指定作成 + checkpoint 作成時の space warning と quota warning の結合
	reqCreateTeam := httptest.NewRequest(http.MethodPost, "/v1/branches", strings.NewReader(`{"name":"b-team","base":"prod","owner_team":"payments"}`))
	reqCreateTeam.Header.Set("Content-Type", "application/json")
	recCreateTeam := httptest.NewRecorder()
	hLocal.ServeHTTP(recCreateTeam, reqCreateTeam)
	if recCreateTeam.Code != http.StatusAccepted {
		t.Fatalf("create team branch status = %d: %s", recCreateTeam.Code, recCreateTeam.Body.String())
	}
	var opTeam map[string]any
	_ = json.Unmarshal(recCreateTeam.Body.Bytes(), &opTeam)
	waitOp(t, f, fmt.Sprint(opTeam["id"]))
	if uf.lastTeam != "payments" {
		t.Fatalf("admin explicit owner_team = %q, want payments", uf.lastTeam)
	}

	uf.warnings = []domain.QuotaWarning{{Scope: "branch", Subject: "b-old", Status: domain.QuotaStatusWarning, UsedBytes: 8 << 30, LimitBytes: 10 << 30, UsagePercent: 80}}
	reqCP := httptest.NewRequest(http.MethodPost, "/v1/branches/b-old/checkpoints", strings.NewReader(`{"name":"cp-warn"}`))
	reqCP.Header.Set("Content-Type", "application/json")
	recCP := httptest.NewRecorder()
	hLocal.ServeHTTP(recCP, reqCP)
	if recCP.Code != http.StatusCreated {
		t.Fatalf("checkpoint status = %d: %s", recCP.Code, recCP.Body.String())
	}
	if !strings.Contains(recCP.Header().Get("X-Db-Branch-Quota-Warning"), "branch=b-old") {
		t.Fatalf("missing X-Db-Branch-Quota-Warning: %q", recCP.Header().Get("X-Db-Branch-Quota-Warning"))
	}
	var cpResp map[string]any
	_ = json.Unmarshal(recCP.Body.Bytes(), &cpResp)
	warnStr := fmt.Sprint(cpResp["warning"])
	if !strings.Contains(warnStr, "half of the pool's free space") || !strings.Contains(warnStr, "disk quota warning") {
		t.Fatalf("expected combined checkpoint warning, got %q", warnStr)
	}

	// 4. UsageReport がエラーを返した場合はエラー応答
	uf.repErr = domain.ErrNoLeader
	reqErr := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	recErr := httptest.NewRecorder()
	hLocal.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("UsageReport error status = %d, want 503", recErr.Code)
	}
}

type extFuncAuth func(context.Context, ext.Credentials) (ext.Principal, error)

func (f extFuncAuth) Authenticate(ctx context.Context, c ext.Credentials) (ext.Principal, error) {
	return f(ctx, c)
}
