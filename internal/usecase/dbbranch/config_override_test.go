package dbbranch_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

type validatingFakeServer struct {
	*fakeServer
	validateErr  map[string]error
	validateSeen []domain.Server
	inspectRes   domain.EffectiveConfig
}

func (v *validatingFakeServer) ValidateConfig(_ context.Context, s domain.Server) error {
	v.validateSeen = append(v.validateSeen, s)
	if err := v.validateErr[s.Runtime.String()]; err != nil {
		return err
	}
	return nil
}

func (v *validatingFakeServer) InspectConfig(_ context.Context, s domain.Server) domain.EffectiveConfig {
	if len(v.inspectRes.Entries) > 0 || len(v.inspectRes.Warnings) > 0 {
		return v.inspectRes
	}
	layered := domain.LayerConfigOverrides(s.Runtime.Engine, s.EngineConfig, s.BaseConfig, s.Extra)
	return domain.EffectiveConfig{Entries: layered.Entries, Warnings: layered.Warnings}
}

type listableRuntimes struct {
	fakeRuntimes
	list []domain.RuntimeRef
}

func (r listableRuntimes) List(context.Context) ([]domain.RuntimeRef, error) {
	return r.list, nil
}

func TestConfigOverride_エンジン既定とベース上書きがベースとブランチとフォークに伝播する(t *testing.T) {
	e := newEnv(t)
	vs := &validatingFakeServer{fakeServer: e.server, validateErr: map[string]error{}}
	e.svc.Servers[domain.MySQL] = vs
	e.svc.Runtimes = listableRuntimes{
		fakeRuntimes: fakeRuntimes{installed: map[domain.RuntimeRef]bool{mysql84: true}},
		list:         []domain.RuntimeRef{mysql84},
	}

	e.svc.SetEngineConfigs(map[domain.Engine]string{
		domain.MySQL: "max_connections=200\n",
	})
	e.withBase(t)

	res, err := e.svc.SetBaseConfig(ctx, name("prod"), "max_connections=400\n")
	if err != nil {
		t.Fatalf("SetBaseConfig: %v", err)
	}
	if res.Base.ConfigOverride != "max_connections=400\n" {
		t.Fatalf("ConfigOverride = %q", res.Base.ConfigOverride)
	}
	if len(vs.validateSeen) != 1 || vs.validateSeen[0].EngineConfig != "max_connections=200\n" || vs.validateSeen[0].BaseConfig != "max_connections=400\n" {
		t.Fatalf("ValidateConfig saw %+v", vs.validateSeen)
	}

	// Base start receives both EngineConfig and BaseConfig.
	if err := e.svc.StartBase(ctx, name("prod")); err != nil {
		t.Fatalf("StartBase: %v", err)
	}
	lastBase := vs.started[len(vs.started)-1]
	if lastBase.EngineConfig != "max_connections=200\n" || lastBase.BaseConfig != "max_connections=400\n" {
		t.Fatalf("StartBase spec = %+v", lastBase)
	}

	// Branch start receives both EngineConfig and BaseConfig.
	_ = e.withBranch(t, "feat")
	lastBranch := vs.started[len(vs.started)-1]
	if lastBranch.EngineConfig != "max_connections=200\n" || lastBranch.BaseConfig != "max_connections=400\n" {
		t.Fatalf("CreateBranch spec = %+v", lastBranch)
	}

	// InspectBaseConfig and InspectBranchConfig return layered views.
	bView, err := e.svc.InspectBaseConfig(ctx, name("prod"))
	if err != nil {
		t.Fatalf("InspectBaseConfig: %v", err)
	}
	if bView.EngineOverride != "max_connections=200\n" || bView.BaseOverride != "max_connections=400\n" {
		t.Fatalf("InspectBaseConfig = %+v", bView)
	}
	brView, err := e.svc.InspectBranchConfig(ctx, name("feat"))
	if err != nil {
		t.Fatalf("InspectBranchConfig: %v", err)
	}
	if brView.BaseOverride != "max_connections=400\n" {
		t.Fatalf("InspectBranchConfig = %+v", brView)
	}

	// Clearing base config updates store and takes effect on next start.
	if _, err := e.svc.SetBaseConfig(ctx, name("prod"), ""); err != nil {
		t.Fatalf("clear SetBaseConfig: %v", err)
	}
	if _, err := e.svc.PauseBranch(ctx, name("feat"), nil); err != nil {
		t.Fatalf("PauseBranch: %v", err)
	}
	if _, err := e.svc.ResumeBranch(ctx, name("feat"), nil); err != nil {
		t.Fatalf("ResumeBranch: %v", err)
	}
	resumed := vs.started[len(vs.started)-1]
	if resumed.BaseConfig != "" || resumed.EngineConfig != "max_connections=200\n" {
		t.Fatalf("resumed spec = %+v", resumed)
	}
}

func TestConfigOverride_保存時バリデーションとモジュール警告と非対応エンジン拒否(t *testing.T) {
	e := newEnv(t)
	m80 := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}
	vs := &validatingFakeServer{
		fakeServer: e.server,
		validateErr: map[string]error{
			m80.String():     errors.New("unknown variable 'new_84_opt=1'"),
			mysql84.String(): nil,
		},
	}
	e.svc.Servers[domain.MySQL] = vs
	e.svc.Runtimes = listableRuntimes{
		fakeRuntimes: fakeRuntimes{installed: map[domain.RuntimeRef]bool{m80: true, mysql84: true}},
		list:         []domain.RuntimeRef{m80, mysql84},
	}
	e.svc.ServerOptions = func(_ context.Context, br domain.Branch, _ bool) ([]string, error) {
		if br.Record {
			return []string{"binlog_row_image=FULL"}, nil
		}
		return nil, nil
	}
	var logged []string
	e.svc.Logf = func(format string, args ...any) {
		logged = append(logged, format)
	}

	// Passes on 8.4, fails on 8.0 -> allowed with warning about 8.0.
	warnings, err := e.svc.ValidateEngineConfig(ctx, domain.MySQL, "new_84_opt=1\nbinlog_row_image=MINIMAL\n")
	if err != nil {
		t.Fatalf("ValidateEngineConfig: %v", err)
	}
	if len(warnings) < 2 {
		t.Fatalf("expected runtime compatibility + module collision warnings, got %v", warnings)
	}

	// Fails on all installed runtimes -> rejected.
	vs.validateErr[mysql84.String()] = errors.New("unknown variable 'bogus=1'")
	if _, err := e.svc.ValidateEngineConfig(ctx, domain.MySQL, "bogus=1\n"); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ErrInvalidConfigOverride when all runtimes fail, got %v", err)
	}

	// Forbidden key rejected without calling runtime validator.
	if _, err := e.svc.ValidateEngineConfig(ctx, domain.MySQL, "datadir=/tmp\n"); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ErrInvalidConfigOverride for forbidden key, got %v", err)
	}

	// SetBaseConfig rejects invalid syntax / forbidden key / runtime failure.
	e.withBase(t)
	vs.validateErr[mysql84.String()] = errors.New("unknown variable 'bad_base=1'")
	if _, err := e.svc.SetBaseConfig(ctx, name("prod"), "bad_base=1\n"); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected SetBaseConfig runtime validation failure, got %v", err)
	}
	if _, err := e.svc.SetBaseConfig(ctx, name("prod"), "datadir=/tmp\n"); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected SetBaseConfig forbidden key failure, got %v", err)
	}

	// Unsupported external engine base is rejected.
	extRT := domain.RuntimeRef{Engine: domain.Engine("clickhouse"), Version: "26.1"}
	_ = e.store.PutBase(ctx, domain.Base{Name: name("ch"), Runtime: extRT, Status: domain.BaseReady})
	if _, err := e.svc.SetBaseConfig(ctx, name("ch"), "foo=bar"); !errors.Is(err, domain.ErrFeatureNotSupported) {
		t.Fatalf("expected ErrFeatureNotSupported for clickhouse, got %v", err)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "binlog_row_image") {
		t.Errorf("expected binlog_row_image collision warning in %v", warnings)
	}
	// Empty override clears warnings and returns nil.
	if w, err := e.svc.ValidateEngineConfig(ctx, domain.MySQL, ""); err != nil || len(w) != 0 {
		t.Fatalf("empty ValidateEngineConfig = (%v, %v)", w, err)
	}
	// Error paths for SetBaseConfig / InspectBaseConfig / InspectBranchConfig.
	if _, err := e.svc.SetBaseConfig(ctx, name("missing"), "max_connections=100"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing base SetBaseConfig = %v", err)
	}
	if _, err := e.svc.InspectBaseConfig(ctx, name("missing")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing base InspectBaseConfig = %v", err)
	}
	if _, err := e.svc.InspectBaseConfig(ctx, name("ch")); !errors.Is(err, domain.ErrFeatureNotSupported) {
		t.Fatalf("unsupported InspectBaseConfig = %v", err)
	}
	if _, err := e.svc.InspectBranchConfig(ctx, name("missing")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing branch InspectBranchConfig = %v", err)
	}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("ch-br"), Base: name("ch"), Runtime: extRT, Status: domain.BranchReady, Port: 40003})
	if _, err := e.svc.InspectBranchConfig(ctx, name("ch-br")); !errors.Is(err, domain.ErrFeatureNotSupported) {
		t.Fatalf("unsupported InspectBranchConfig = %v", err)
	}
	// ErrInvalidConfigOverride returned directly by ConfigValidator is preserved.
	vs.validateErr[mysql84.String()] = domain.ErrInvalidConfigOverride
	if _, err := e.svc.SetBaseConfig(ctx, name("prod"), "bad_base=1\n"); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ErrInvalidConfigOverride, got %v", err)
	}
	vs.validateErr[mysql84.String()] = nil
	// Storage.Info error in InspectBaseConfig/InspectBranchConfig falls back gracefully.
	e.storage.failOn = "info"
	if view, err := e.svc.InspectBaseConfig(ctx, name("prod")); err != nil || view.Runtime == "" {
		t.Fatalf("InspectBaseConfig fallback = (%+v, %v)", view, err)
	}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("br-fb"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchReady, Port: 40002})
	if view, err := e.svc.InspectBranchConfig(ctx, name("br-fb")); err != nil || view.Runtime == "" {
		t.Fatalf("InspectBranchConfig fallback = (%+v, %v)", view, err)
	}
	e.storage.failOn = ""
	// Failing store on SetBaseConfig.
	fs := &failingStore{Store: e.store, failOn: "set-config"}
	e.svc.Store = fs
	if _, err := e.svc.SetBaseConfig(ctx, name("prod"), ""); !errors.Is(err, errStore) {
		t.Fatalf("failingStore SetBaseConfig = %v", err)
	}
	e.svc.Store = e.store
	// No runtimes installed skips binary validation cleanly.
	e.svc.Runtimes = fakeRuntimes{}
	if _, err := e.svc.ValidateEngineConfig(ctx, domain.MySQL, "max_connections=100"); err != nil {
		t.Fatalf("ValidateEngineConfig without runtimes = %v", err)
	}
	// warnConfig forwards warnings to Logf.
	e.svc.SetEngineConfigs(map[domain.Engine]string{domain.MySQL: "binlog_row_image=MINIMAL\n"})
	e.svc.Runtimes = fakeRuntimes{installed: map[domain.RuntimeRef]bool{mysql84: true}}
	e.svc.Servers[domain.MySQL] = e.server // fallback inspectSpec without ConfigInspector
	if view, err := e.svc.InspectBaseConfig(ctx, name("prod")); err != nil || len(view.Effective) == 0 {
		t.Fatalf("InspectBaseConfig without inspector = (%+v, %v)", view, err)
	}
	e.svc.SetEngineConfigs(nil)
	_ = logged
}

func TestConfigOverride_Forkで親のベース設定とエンジン既定を引き継ぐ(t *testing.T) {
	z := newZEnv(t)
	z.withBase(t)
	z.svc.SetEngineConfigs(map[domain.Engine]string{domain.MySQL: "max_connections=200\n"})
	if _, err := z.svc.SetBaseConfig(ctx, name("prod"), "max_connections=450\n"); err != nil {
		t.Fatalf("SetBaseConfig: %v", err)
	}
	z.withBranch(t, "x")
	if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("x-fork")}, nil); err != nil {
		t.Fatalf("ForkBranch: %v", err)
	}
	last := z.server.started[len(z.server.started)-1]
	if last.EngineConfig != "max_connections=200\n" || last.BaseConfig != "max_connections=450\n" {
		t.Fatalf("ForkBranch spec = %+v", last)
	}
	// Exercise Logf warning callback on branch start.
	z.svc.Logf = func(string, ...any) {}
	_, _ = z.svc.PauseBranch(ctx, name("x-fork"), nil)
	_, _ = z.svc.ResumeBranch(ctx, name("x-fork"), nil)
	lastResumed := z.server.started[len(z.server.started)-1]
	if lastResumed.OnConfigWarnings != nil {
		lastResumed.OnConfigWarnings([]string{"warn1"})
	}
}
