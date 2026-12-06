package filestore_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
)

func TestFileStore_OAuthの保存消費ローテーション猶予と再利用検知が動く(t *testing.T) {
	ctx := context.Background()
	st := &filestore.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	c := domain.OAuthClient{ID: "oc_1", Name: "Claude Code", RedirectURIs: []string{"http://127.0.0.1:5000/cb"}, CreatedAt: now, LastUsedAt: now}
	if err := st.PutOAuthClient(ctx, c); err != nil {
		t.Fatal(err)
	}
	if list, err := st.ListOAuthClients(ctx); err != nil || len(list) != 1 {
		t.Fatalf("ListOAuthClients = %v, %v", list, err)
	}
	if got, err := st.GetOAuthClient(ctx, "oc_1"); err != nil || got.Name != "Claude Code" {
		t.Fatalf("GetOAuthClient = %+v, %v", got, err)
	}

	code := domain.OAuthCode{ID: "ocd_1", Hash: "h1", ClientID: "oc_1", ExpiresAt: now.Add(time.Minute)}
	if err := st.PutOAuthCode(ctx, code); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ConsumeOAuthCode(ctx, "ocd_1"); err != nil || got.Hash != "h1" {
		t.Fatalf("ConsumeOAuthCode = %+v, %v", got, err)
	}
	if _, err := st.ConsumeOAuthCode(ctx, "ocd_1"); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Fatalf("second consume = %v", err)
	}

	g := domain.OAuthGrant{ID: "oa_1", ClientID: "oc_1", ClientName: "Claude Code", Owner: "admin", AccessHash: "ah1", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "rh1", RefreshExpiresAt: now.Add(24 * time.Hour), CreatedAt: now, UpdatedAt: now}
	if err := st.PutOAuthGrant(ctx, g); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah2", NewAccessExp: now.Add(2 * time.Hour),
		NewRefreshHash: "rh2", NewRefreshExp: now.Add(48 * time.Hour), Now: now.Add(time.Minute), Grace: 30 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah3", NewAccessExp: now.Add(3 * time.Hour),
		NewRefreshHash: "rh3", NewRefreshExp: now.Add(48 * time.Hour), Now: now.Add(75 * time.Second), Grace: 30 * time.Second,
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Fatalf("grace replay = %v", err)
	}
	if _, err := st.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah3", NewAccessExp: now.Add(3 * time.Hour),
		NewRefreshHash: "rh3", NewRefreshExp: now.Add(48 * time.Hour), Now: now.Add(95 * time.Second), Grace: 30 * time.Second,
	}); !errors.Is(err, domain.ErrOAuthTokenReuse) {
		t.Fatalf("late replay = %v", err)
	}
	if _, err := st.GetOAuthGrant(ctx, "oa_1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("grant after reuse = %v", err)
	}
	if err := st.DeleteOAuthClient(ctx, "oc_1"); err != nil {
		t.Fatal(err)
	}
}

func TestFileStore_OAuthの一覧削除スナップショットと未検出エラーを検証する(t *testing.T) {
	ctx := context.Background()
	st := &filestore.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	if err := st.DeleteOAuthClient(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteOAuthClient missing = %v", err)
	}
	if err := st.DeleteOAuthCode(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteOAuthCode missing = %v", err)
	}
	if err := st.DeleteOAuthGrant(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteOAuthGrant missing = %v", err)
	}
	if _, err := st.GetOAuthClient(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetOAuthClient missing = %v", err)
	}
	if _, err := st.GetOAuthGrant(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetOAuthGrant missing = %v", err)
	}

	_ = st.PutOAuthClient(ctx, domain.OAuthClient{ID: "oc_1", Name: "C1", CreatedAt: now})
	_ = st.PutOAuthCode(ctx, domain.OAuthCode{ID: "ocd_1", ClientID: "oc_1", ExpiresAt: now.Add(time.Minute)})
	_ = st.PutOAuthGrant(ctx, domain.OAuthGrant{ID: "oa_1", ClientID: "oc_1", ClientName: "C1", Owner: "admin", CreatedAt: now})

	if list, err := st.ListOAuthCodes(ctx); err != nil || len(list) != 1 {
		t.Errorf("ListOAuthCodes = %v, %v", list, err)
	}
	if list, err := st.ListOAuthGrants(ctx); err != nil || len(list) != 1 {
		t.Errorf("ListOAuthGrants = %v, %v", list, err)
	}
	snap, err := st.Snapshot()
	if err != nil || len(snap.OAuthClients) != 1 || len(snap.OAuthGrants) != 1 {
		t.Errorf("Snapshot = %+v, %v", snap, err)
	}
	if err := st.DeleteOAuthCode(ctx, "ocd_1"); err != nil {
		t.Errorf("DeleteOAuthCode: %v", err)
	}
	if err := st.DeleteOAuthGrant(ctx, "oa_1"); err != nil {
		t.Errorf("DeleteOAuthGrant: %v", err)
	}
}
