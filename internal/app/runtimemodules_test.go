package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimegrpc"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/arccap"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/module"
	pb "github.com/db-branch/db-branch/pkg/ext/proto/runtime/v1"
)

type fakeUpgradeModule struct {
	pb.UnimplementedRuntimeServer
	spec      *pb.EngineSpec
	pathCalls [][2]string
	pathErr   error
	dsnCalls  []*pb.FormatDSNRequest
	dsnResp   string
	dsnErr    error
}

func (f *fakeUpgradeModule) Describe(context.Context, *pb.DescribeRequest) (*pb.EngineSpec, error) {
	return f.spec, nil
}

func (f *fakeUpgradeModule) FormatDSN(_ context.Context, r *pb.FormatDSNRequest) (*pb.FormatDSNResponse, error) {
	f.dsnCalls = append(f.dsnCalls, r)
	if f.dsnErr != nil {
		return nil, f.dsnErr
	}
	return &pb.FormatDSNResponse{Dsn: f.dsnResp}, nil
}

func (f *fakeUpgradeModule) CheckUpgradePath(_ context.Context, r *pb.CheckUpgradePathRequest) (*pb.Empty, error) {
	f.pathCalls = append(f.pathCalls, [2]string{r.GetFromVersion(), r.GetToVersion()})
	if f.pathErr != nil {
		return nil, f.pathErr
	}
	return &pb.Empty{}, nil
}

func connectTestProvider(t *testing.T, srv pb.RuntimeServer) *runtimegrpc.Provider {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	pb.RegisterRuntimeServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return runtimegrpc.New(conn)
}

func TestAttachEngine_upgrade宣言ありならCheckUpgradePathをプロバイダに配線する(t *testing.T) {
	c := config.Default()
	c.DataDir = t.TempDir()
	c.Pool = "tank"
	a, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	const engine = "attachup"
	mod := &fakeUpgradeModule{
		spec: &pb.EngineSpec{
			Engine:       engine,
			DisplayName:  "AttachUp",
			Protocols:    []*pb.ProtocolPort{{Name: "sql", Primary: true}},
			Capabilities: &pb.Capabilities{Upgrade: true},
		},
	}
	p := connectTestProvider(t, mod)
	m := domain.RuntimeManifest{
		Engine:       engine,
		DisplayName:  "AttachUp",
		Protocols:    []domain.ManifestPort{{Name: "sql", Primary: true}},
		Capabilities: map[string]bool{"upgrade": true},
	}
	if err := attachEngine(a, c, m, p, discardLog()); err != nil {
		t.Fatalf("attachEngine: %v", err)
	}

	from := domain.RuntimeRef{Engine: engine, Version: "1.0"}
	to := domain.RuntimeRef{Engine: engine, Version: "2.0"}
	if err := domain.DefaultRuntimes.CheckUpgradePath(from, to); err != nil {
		t.Fatalf("CheckUpgradePath allowed path: %v", err)
	}
	if len(mod.pathCalls) != 1 || mod.pathCalls[0] != [2]string{"1.0", "2.0"} {
		t.Fatalf("pathCalls = %v", mod.pathCalls)
	}

	mod.pathErr = status.Error(codes.FailedPrecondition, "major jump forbidden")
	err = domain.DefaultRuntimes.CheckUpgradePath(from, to)
	if err == nil || !strings.Contains(err.Error(), "major jump forbidden") {
		t.Fatalf("CheckUpgradePath refused path err = %v", err)
	}

	svc, err := a.Branches()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.Servers[domain.Engine(engine)].(domain.Upgrader); !ok {
		t.Fatalf("attached DBServer does not implement domain.Upgrader")
	}
}

func TestAttachEngine_upgrade宣言なしならCheckUpgradePathを設定しない(t *testing.T) {
	c := config.Default()
	c.DataDir = t.TempDir()
	a, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	const engine = "attachnoup"
	mod := &fakeUpgradeModule{
		spec: &pb.EngineSpec{
			Engine:       engine,
			DisplayName:  "AttachNoUp",
			Protocols:    []*pb.ProtocolPort{{Name: "sql", Primary: true}},
			Capabilities: &pb.Capabilities{Query: true},
		},
		pathErr: status.Error(codes.Internal, "must not be called"),
	}
	p := connectTestProvider(t, mod)
	m := domain.RuntimeManifest{
		Engine:       engine,
		DisplayName:  "AttachNoUp",
		Protocols:    []domain.ManifestPort{{Name: "sql", Primary: true}},
		Capabilities: map[string]bool{"query": true},
	}
	if err := attachEngine(a, c, m, p, discardLog()); err != nil {
		t.Fatalf("attachEngine: %v", err)
	}
	spec, ok := domain.DefaultRuntimes.Spec(domain.Engine(engine))
	if !ok {
		t.Fatalf("engine %s not registered", engine)
	}
	if spec.CheckUpgradePath != nil {
		t.Fatal("CheckUpgradePath must be nil when upgrade capability is false")
	}
	from := domain.RuntimeRef{Engine: engine, Version: "1.0"}
	to := domain.RuntimeRef{Engine: engine, Version: "2.0"}
	if err := domain.DefaultRuntimes.CheckUpgradePath(from, to); err != nil {
		t.Fatalf("CheckUpgradePath without engine validator: %v", err)
	}
	if len(mod.pathCalls) != 0 {
		t.Fatalf("provider CheckUpgradePath must not be called: %v", mod.pathCalls)
	}
}

func TestAttachEngine_FormatDSNをモジュールのFormatDSNに配線する(t *testing.T) {
	c := config.Default()
	c.DataDir = t.TempDir()
	c.Pool = "tank"
	a, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	const engine = "attachdsn"
	wantDSN := "attachdsn://u:pw@10.0.0.5:27017/?authSource=admin&directConnection=true"
	mod := &fakeUpgradeModule{
		spec: &pb.EngineSpec{
			Engine:      engine,
			DisplayName: "AttachDSN",
			Protocols:   []*pb.ProtocolPort{{Name: "doc", Primary: true}},
		},
		dsnResp: wantDSN,
	}
	p := connectTestProvider(t, mod)
	m := domain.RuntimeManifest{
		Engine:      engine,
		DisplayName: "AttachDSN",
		Protocols:   []domain.ManifestPort{{Name: "doc", Primary: true}},
	}
	if err := attachEngine(a, c, m, p, discardLog()); err != nil {
		t.Fatalf("attachEngine: %v", err)
	}

	br := domain.Branch{
		Runtime:  domain.RuntimeRef{Engine: engine, Version: "8.0.38"},
		Port:     27017,
		User:     "u",
		Password: "pw",
	}
	if got := br.DSN("10.0.0.5"); got != wantDSN {
		t.Fatalf("Branch.DSN = %q, want %q", got, wantDSN)
	}
	if len(mod.dsnCalls) != 1 {
		t.Fatalf("dsnCalls = %d, want 1", len(mod.dsnCalls))
	}
	req := mod.dsnCalls[0]
	if req.GetHost() != "10.0.0.5" || req.GetUser() != "u" || req.GetPassword() != "pw" ||
		req.GetInstance().GetPorts()["doc"] != 27017 {
		t.Fatalf("FormatDSN request = %+v", req)
	}

	mod.dsnErr = status.Error(codes.Unavailable, "module down")
	wantFallback := "attachdsn://u:pw@10.0.0.5:27017/"
	if got := br.DSN("10.0.0.5"); got != wantFallback {
		t.Fatalf("Branch.DSN fallback = %q, want %q", got, wantFallback)
	}

	mod.dsnErr = nil
	mod.dsnResp = ""
	if got := br.DSN("10.0.0.5"); got != wantFallback {
		t.Fatalf("Branch.DSN empty response fallback = %q, want %q", got, wantFallback)
	}

	if got := primaryProtocolName([]domain.ProtocolPort{{Name: "first"}}); got != "first" {
		t.Fatalf("primaryProtocolName fallback = %q, want first", got)
	}
	if got := primaryProtocolName(nil); got != "" {
		t.Fatalf("primaryProtocolName(nil) = %q, want empty", got)
	}
}

func TestPendingModules_バージョン不一致のランタイムモジュールもpendingになる(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: t.TempDir() + "/state.json"}
	spec := domain.ModuleSpec{
		Name: "rt-clickhouse", Version: "0.2.0", Wanted: true,
		Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub,
	}
	if err := st.PutModule(ctx, spec); err != nil {
		t.Fatal(err)
	}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	wCtx, wCancel := context.WithCancel(ctx)
	defer wCancel()
	_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, map[string]string{"clickhouse": "0.1.0"},
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)

	got := srv.PendingModules()
	if len(got) != 1 || got[0] != "rt-clickhouse" {
		t.Errorf("PendingModules (0.1.0 vs 0.2.0) = %v, want [rt-clickhouse]", got)
	}
}

func TestModuleSyncer_RuntimeChanged時のみエージェント再起動を呼ぶ(t *testing.T) {
	var restarts int
	syncer := &moduleSyncer{
		adopt:         func(context.Context) error { return nil },
		sync:          func(context.Context) (module.SyncResult, error) { return module.SyncResult{Changed: true, RuntimeChanged: true}, nil },
		restartAgent:  func(context.Context) error { restarts++; return nil },
		problems:      &moduleProblems{m: map[string]string{}},
		node:          "node1",
		log:           discardLog(),
		baseDelay:     30,
		maxBackoff:    300,
		failThreshold: 2,
	}
	syncer.step(context.Background())
	if restarts != 1 {
		t.Errorf("restarts = %d, want 1", restarts)
	}

	syncer.sync = func(context.Context) (module.SyncResult, error) { return module.SyncResult{Changed: true, RuntimeChanged: false}, nil }
	syncer.step(context.Background())
	if restarts != 1 {
		t.Errorf("restarts after non-runtime change = %d, want 1", restarts)
	}

	// Restart must still fire even when another module failed in the same pass.
	syncer.sync = func(context.Context) (module.SyncResult, error) {
		return module.SyncResult{Changed: true, RuntimeChanged: true}, errors.New("other module failed")
	}
	syncer.step(context.Background())
	if restarts != 2 {
		t.Errorf("restarts when RuntimeChanged alongside sync err = %d, want 2", restarts)
	}

	// If restartAgent fails transiently, subsequent step calls must retry
	// even after RuntimeChanged becomes false on disk.
	failRestart := true
	syncer.restartAgent = func(context.Context) error {
		restarts++
		if failRestart {
			failRestart = false
			return errors.New("dbus transient error")
		}
		return nil
	}
	syncer.sync = func(context.Context) (module.SyncResult, error) {
		return module.SyncResult{Changed: true, RuntimeChanged: true}, nil
	}
	syncer.step(context.Background())
	syncer.sync = func(context.Context) (module.SyncResult, error) {
		return module.SyncResult{}, nil
	}
	syncer.step(context.Background())
	if restarts != 4 {
		t.Errorf("restarts with retry after failed restartAgent = %d, want 4", restarts)
	}

	// newClusterRuntimeModuleSync must wire Usage so Remove does not panic.
	syncCfg := config.Default()
	syncCfg.DataDir = t.TempDir()
	syncStore := &filestore.Store{Path: t.TempDir() + "/state.json"}
	chBase, err := domain.ParseName("ch-active")
	if err != nil {
		t.Fatal(err)
	}
	if err := syncStore.PutBase(context.Background(), domain.Base{
		Name: chBase, Runtime: domain.RuntimeRef{Engine: "clickhouse", Version: "24.8"},
	}); err != nil {
		t.Fatal(err)
	}
	cs := newClusterRuntimeModuleSync(syncCfg, storeUsageChecker{store: syncStore})
	if cs.svc.Usage == nil {
		t.Fatal("clusterRuntimeModuleSync.svc.Usage must not be nil")
	}
	bases, branches, err := cs.svc.Usage.InUse(context.Background(), "clickhouse")
	if err != nil || len(bases) != 1 || bases[0] != "ch-active" || len(branches) != 0 {
		t.Errorf("clusterRuntimeModuleSync Usage.InUse = (%v, %v, %v), want ([ch-active], nil, nil)", bases, branches, err)
	}
}

func TestStoreUsageChecker_ベースとブランチのエンジン使用中を検出する(t *testing.T) {
	ctx := context.Background()
	st := &filestore.Store{Path: t.TempDir() + "/state.json"}
	rt := domain.RuntimeRef{Engine: "clickhouse", Version: "24.8"}
	baseName, err := domain.ParseName("ch-base")
	if err != nil {
		t.Fatal(err)
	}
	brName, err := domain.ParseName("ch-br")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutBase(ctx, domain.Base{Name: baseName, Runtime: rt}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutBranch(ctx, domain.Branch{Name: brName, Runtime: rt}); err != nil {
		t.Fatal(err)
	}
	chk := storeUsageChecker{store: st}
	bases, branches, err := chk.InUse(ctx, "clickhouse")
	if err != nil {
		t.Fatal(err)
	}
	if len(bases) != 1 || bases[0] != "ch-base" || len(branches) != 1 || branches[0] != "ch-br" {
		t.Errorf("InUse = bases:%v branches:%v", bases, branches)
	}
}

func TestOpenClusterModuleArtifact_リーダーから指定バージョンとアーキテクチャを取得できる(t *testing.T) {
	payload := []byte("fake tar gz archive")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	st := &filestore.Store{Path: t.TempDir() + "/state.json"}
	ctx := context.Background()
	spec := domain.ModuleSpec{
		Name: "rt-clickhouse", Version: "0.2.0", Wanted: true,
		Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub,
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {Name: "rt.tar.gz", URL: srv.URL + "/rt.tar.gz", SHA256: hexSum, Size: int64(len(payload))},
		},
	}
	if err := st.PutModule(ctx, spec); err != nil {
		t.Fatal(err)
	}
	art, ok := domain.RuntimeModuleArtifact(spec, "amd64")
	if !ok {
		t.Fatal("RuntimeModuleArtifact returned ok=false")
	}
	rc, err := openClusterModuleArtifact(ctx, st, t.TempDir(), srv.Client(), domain.RuntimeModuleName(string(art.Ref.Engine)), art.Ref.Version, art.Arch)
	if err != nil {
		t.Fatalf("openClusterModuleArtifact: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != string(payload) {
		t.Errorf("got = %q, err = %v", got, err)
	}
}
