package raftstore_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
)

func TestMCPOAuth_プロトコル38のコマンドは混在クラスタでErrClusterUpgradingを返し全ノード38で動く(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolMCPOAuth {
		t.Fatalf("Protocol = %d, below domain.ProtocolMCPOAuth (%d)", raftstore.Protocol, domain.ProtocolMCPOAuth)
	}
	ctx := context.Background()
	l := newCluster(t, 1).leader(t)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Mixed cluster: one node on Protocol 37 blocks OAuth commands.
	_ = l.PutNode(ctx, domain.Node{Name: "old", Protocol: domain.ProtocolMCPOAuth - 1})
	c := domain.OAuthClient{ID: "oc_1", Name: "Claude Code", RedirectURIs: []string{"http://127.0.0.1:5000/cb"}, CreatedAt: now, LastUsedAt: now}
	if err := l.PutOAuthClient(ctx, c); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("PutOAuthClient with old node = %v, want ErrClusterUpgrading", err)
	}
	code := domain.OAuthCode{ID: "ocd_1", Hash: "h1", ClientID: "oc_1", RedirectURI: "http://127.0.0.1:5000/cb", CodeChallenge: "c", Scope: "branches", Resource: "https://n1/v1/mcp", Owner: "admin", ExpiresAt: now.Add(time.Minute)}
	if err := l.PutOAuthCode(ctx, code); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("PutOAuthCode with old node = %v, want ErrClusterUpgrading", err)
	}
	grant := domain.OAuthGrant{ID: "oa_1", ClientID: "oc_1", ClientName: "Claude Code", Owner: "admin", Scope: "branches", Resource: "https://n1/v1/mcp", AccessHash: "ah1", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "rh1", RefreshExpiresAt: now.Add(24 * time.Hour), CreatedAt: now, UpdatedAt: now}
	if err := l.PutOAuthGrant(ctx, grant); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("PutOAuthGrant with old node = %v, want ErrClusterUpgrading", err)
	}

	// Once all nodes speak Protocol 38, everything succeeds.
	_ = l.PutNode(ctx, domain.Node{Name: "old", Protocol: domain.ProtocolMCPOAuth})
	if err := l.PutOAuthClient(ctx, c); err != nil {
		t.Fatalf("PutOAuthClient: %v", err)
	}
	if list, err := l.ListOAuthClients(ctx); err != nil || len(list) != 1 {
		t.Fatalf("ListOAuthClients = %v, %v", list, err)
	}
	if got, err := l.GetOAuthClient(ctx, "oc_1"); err != nil || got.Name != "Claude Code" {
		t.Fatalf("GetOAuthClient = %+v, %v", got, err)
	}
	if err := l.PutOAuthCode(ctx, code); err != nil {
		t.Fatalf("PutOAuthCode: %v", err)
	}
	if list, err := l.ListOAuthCodes(ctx); err != nil || len(list) != 1 {
		t.Fatalf("ListOAuthCodes = %v, %v", list, err)
	}
	gotCode, err := l.ConsumeOAuthCode(ctx, "ocd_1")
	if err != nil || gotCode.Hash != "h1" {
		t.Fatalf("ConsumeOAuthCode = %+v, %v", gotCode, err)
	}
	if _, err := l.ConsumeOAuthCode(ctx, "ocd_1"); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Fatalf("second ConsumeOAuthCode = %v, want ErrOAuthInvalidGrant", err)
	}

	// DeleteOAuthCode
	_ = l.PutOAuthCode(ctx, code)
	if err := l.DeleteOAuthCode(ctx, "ocd_1"); err != nil {
		t.Fatalf("DeleteOAuthCode: %v", err)
	}
	if err := l.DeleteOAuthCode(ctx, "ocd_1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteOAuthCode missing = %v", err)
	}

	if err := l.PutOAuthGrant(ctx, grant); err != nil {
		t.Fatalf("PutOAuthGrant: %v", err)
	}
	if list, err := l.ListOAuthGrants(ctx); err != nil || len(list) != 1 {
		t.Fatalf("ListOAuthGrants = %v, %v", list, err)
	}
	// Rotate refresh token: rh1 -> rh2.
	rot, err := l.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah2", NewAccessExp: now.Add(2 * time.Hour),
		NewRefreshHash: "rh2", NewRefreshExp: now.Add(48 * time.Hour), Now: now.Add(time.Minute), Grace: 30 * time.Second,
	})
	if err != nil || rot.RefreshHash != "rh2" || rot.PrevRefreshHash != "rh1" {
		t.Fatalf("RotateOAuthRefresh = %+v, %v", rot, err)
	}
	// Replay rh1 within 30s grace -> ErrOAuthInvalidGrant, grant stays alive.
	if _, err := l.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah3", NewAccessExp: now.Add(3 * time.Hour),
		NewRefreshHash: "rh3", NewRefreshExp: now.Add(48 * time.Hour), Now: now.Add(70 * time.Second), Grace: 30 * time.Second,
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Fatalf("grace replay = %v, want ErrOAuthInvalidGrant", err)
	}
	if _, err := l.GetOAuthGrant(ctx, "oa_1"); err != nil {
		t.Fatalf("grant deleted during grace: %v", err)
	}
	// Replay rh1 after 30s grace -> ErrOAuthTokenReuse, grant deleted.
	if _, err := l.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah3", NewAccessExp: now.Add(3 * time.Hour),
		NewRefreshHash: "rh3", NewRefreshExp: now.Add(48 * time.Hour), Now: now.Add(95 * time.Second), Grace: 30 * time.Second,
	}); !errors.Is(err, domain.ErrOAuthTokenReuse) {
		t.Fatalf("late replay = %v, want ErrOAuthTokenReuse", err)
	}
	if _, err := l.GetOAuthGrant(ctx, "oa_1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("grant survived reuse: %v", err)
	}

	// Backup & restore roundtrip for clients and grants, then delete checks.
	_ = l.PutOAuthGrant(ctx, grant)
	var buf bytes.Buffer
	if err := l.WriteBackup(&buf, "n1", now); err != nil {
		t.Fatal(err)
	}
	l2 := newCluster(t, 1).leader(t)
	if _, err := l2.RestoreBackup(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if _, err := l2.GetOAuthClient(ctx, "oc_1"); err != nil {
		t.Errorf("restored client: %v", err)
	}
	if _, err := l2.GetOAuthGrant(ctx, "oa_1"); err != nil {
		t.Errorf("restored grant: %v", err)
	}
	if err := l2.DeleteOAuthGrant(ctx, "oa_1"); err != nil {
		t.Errorf("DeleteOAuthGrant: %v", err)
	}
	if err := l2.DeleteOAuthGrant(ctx, "oa_1"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteOAuthGrant missing: %v", err)
	}
	if err := l2.DeleteOAuthClient(ctx, "oc_1"); err != nil {
		t.Errorf("DeleteOAuthClient: %v", err)
	}
	if err := l2.DeleteOAuthClient(ctx, "oc_1"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteOAuthClient missing: %v", err)
	}
}

func TestMCPOAuth_3ノードクラスタで別ノード発行コードとトークンをフォロワーでも処理できる(t *testing.T) {
	ctx := context.Background()
	cl := newCluster(t, 3)
	cl.registerNodes(t)
	l := cl.leader(t)
	var follower *raftstore.Store
	for _, s := range cl.stores {
		if s != l {
			follower = s
			break
		}
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	_ = l.PutOAuthClient(ctx, domain.OAuthClient{ID: "oc_m", Name: "Multi", RedirectURIs: []string{"https://m.example/cb"}, CreatedAt: now, LastUsedAt: now})
	_ = l.PutOAuthCode(ctx, domain.OAuthCode{ID: "ocd_m", Hash: "hm", ClientID: "oc_m", ExpiresAt: now.Add(time.Minute)})
	got, err := follower.ConsumeOAuthCode(ctx, "ocd_m")
	if err != nil || got.Hash != "hm" {
		t.Fatalf("follower ConsumeOAuthCode = %+v, %v", got, err)
	}
	// Unknown code on follower returns ErrOAuthInvalidGrant.
	if _, err := follower.ConsumeOAuthCode(ctx, "ocd_nope"); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Fatalf("follower ConsumeOAuthCode missing = %v", err)
	}
}
