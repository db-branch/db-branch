package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimestore"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/usage"
	"github.com/db-branch/db-branch/pkg/ext"
)

func TestExpireOnce_未初期化でもpanicせず安全に終了する(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	expireOnce(context.Background(), log, a)
	expireOnce(context.Background(), nil, a)

	if buf.Len() == 0 {
		t.Error("expected debug log when Branches() is not initialized")
	}
}

func TestWireRuntimeCallbacks_未初期化時にInUseはエラーを返しRemoveはランタイムを消さない(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ref := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	store, ok := a.Runtimes.Store.(runtimestore.Store)
	if !ok {
		t.Fatalf("unexpected store type %T", a.Runtimes.Store)
	}
	rtDir := store.Path(ref)
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, ".db-branch-runtime"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wireRuntimeCallbacks(a)

	used, err := a.Runtimes.InUse(context.Background(), ref)
	if used || !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("InUse = (%v, %v), want (false, ErrNotInitialized)", used, err)
	}

	if err := a.Runtimes.Remove(context.Background(), ref); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("Remove = %v, want ErrNotInitialized", err)
	}
	has, err := a.Runtimes.Store.Has(context.Background(), ref)
	if err != nil || !has {
		t.Fatalf("runtime should still be installed after failed Remove: has=%v err=%v", has, err)
	}
}

type failingAuditSink struct {
	err error
}

func (f failingAuditSink) Record(_ context.Context, _ ext.Event) error {
	return f.err
}

func TestCollectAndAuditUsage_監査書き込み失敗時にエラーログを出す(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st := &filestore.Store{Path: filepath.Join(dataDir, "state.json")}

	quotaBranchGB.Store(10)
	quotaWarnPercent.Store(80)
	t.Cleanup(func() {
		quotaBranchGB.Store(0)
		quotaWarnPercent.Store(domain.DefaultQuotaWarnPercent)
	})

	svc := &dbbranch.Service{Store: st, Clock: time.Now, ResourceLimits: resourceLimits}
	bName, _ := domain.ParseName("b1")
	pName, _ := domain.ParseName("prod")
	if err := st.PutBranch(ctx, domain.Branch{Name: bName, Base: pName, Owner: "user:alice", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	col := &usage.Collector{
		Pool:   "tank",
		Reader: fakeUsageReader{branches: map[string]domain.Usage{"b1": {Used: 9 << 30, Written: 9 << 30}}},
		Clock:  time.Now,
	}
	svc.CachedUsage = col.Snapshot

	srv := &httpapi.Server{Ext: ext.Module{AuditSink: failingAuditSink{err: errors.New("disk full")}}}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	collectAndAuditUsage(ctx, col, svc, srv, nil, "n1", log)

	logged := buf.String()
	if !strings.Contains(logged, "audit sink failed") || !strings.Contains(logged, "quota.warning") || !strings.Contains(logged, "disk full") {
		t.Fatalf("expected audit sink error log, got: %q", logged)
	}
}
