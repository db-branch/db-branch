package scripts_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type actionsLock struct {
	Workflows    map[string][]string `yaml:"workflows"`
	Dependencies map[string]struct {
		Ref    string `yaml:"ref"`
		Commit string `yaml:"commit"`
	} `yaml:"dependencies"`
}

func TestWorkflows_全ActionがactionsLockでSHA固定されている(t *testing.T) {
	lockRaw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "actions.lock"))
	if err != nil {
		t.Fatal(err)
	}
	var lock actionsLock
	if err := yaml.Unmarshal(lockRaw, &lock); err != nil {
		t.Fatalf("parse actions.lock: %v", err)
	}

	files, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no workflow files found")
	}
	shaCommit := regexp.MustCompile(`^sha1-[0-9a-f]{40}$`)
	usesLine := regexp.MustCompile(`^\s*-?\s*uses:\s*(.+?)\s*$`)

	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		wfKey := ".github/workflows/" + filepath.Base(f)
		lockedRefs, ok := lock.Workflows[wfKey]
		if !ok {
			t.Errorf("%s is missing from actions.lock workflows", wfKey)
			continue
		}
		for i, line := range strings.Split(string(raw), "\n") {
			m := usesLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			ref := strings.Trim(m[1], `"'`)
			if idx := strings.Index(ref, " #"); idx >= 0 {
				ref = strings.TrimSpace(ref[:idx])
			}
			if !slices.Contains(lockedRefs, ref) {
				t.Errorf("%s:%d uses %q not listed in actions.lock workflows[%q]", filepath.Base(f), i+1, ref, wfKey)
			}
			dep, ok := lock.Dependencies[ref]
			if !ok {
				t.Errorf("%s:%d uses %q missing from actions.lock dependencies", filepath.Base(f), i+1, ref)
				continue
			}
			if !shaCommit.MatchString(dep.Commit) {
				t.Errorf("actions.lock dependencies[%q].commit = %q, want sha1-<40 hex>", ref, dep.Commit)
			}
		}
	}
}

func TestCI_raceテストを実行する(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "go test -race ./...") {
		t.Errorf("ci.yml does not run go test -race ./...")
	}
}

func TestMakefile_integrationにappを含みdebOssでTAGSを空にする(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	var integrationCmd string
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "integration:") && i+1 < len(lines) {
			integrationCmd = lines[i+1]
			break
		}
	}
	if !strings.Contains(integrationCmd, "./internal/app/") {
		t.Errorf("Makefile integration target = %q, want ./internal/app/", integrationCmd)
	}
	if !strings.Contains(s, "deb-oss: override TAGS=") {
		t.Errorf("Makefile deb-oss target must clear TAGS= with override")
	}
}

func decodeNeeds(n yaml.Node) []string {
	switch n.Kind {
	case yaml.ScalarNode:
		return []string{n.Value}
	case yaml.SequenceNode:
		var out []string
		for _, c := range n.Content {
			out = append(out, c.Value)
		}
		return out
	default:
		return nil
	}
}

func TestReleaseWorkflow_debとSHA256SUMSをGitHubReleaseへ添付する(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Needs       yaml.Node         `yaml:"needs"`
			Permissions map[string]string `yaml:"permissions"`
			Environment string            `yaml:"environment"`
			Steps       []struct {
				Uses string         `yaml:"uses"`
				With map[string]any `yaml:"with"`
				Run  string         `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse release.yml: %v", err)
	}

	debRel, ok := wf.Jobs["deb-release"]
	if !ok {
		t.Fatal("release.yml missing deb-release job")
	}
	if debRel.Environment != "release" {
		t.Errorf("deb-release environment = %q, want release", debRel.Environment)
	}
	if debRel.Permissions["contents"] != "write" {
		t.Errorf("deb-release permissions.contents = %q, want write", debRel.Permissions["contents"])
	}
	if !slices.Contains(decodeNeeds(debRel.Needs), "publish") || !slices.Contains(decodeNeeds(debRel.Needs), "verify-tag") {
		t.Errorf("deb-release needs %v should include verify-tag and publish", decodeNeeds(debRel.Needs))
	}

	var downloadedDeb, hashedDeb, signedSums, uploadedRelease, deletedStaleAsc bool
	for _, st := range debRel.Steps {
		if strings.HasPrefix(st.Uses, "actions/download-artifact@") && st.With["pattern"] == "deb-*" {
			downloadedDeb = true
		}
		if strings.Contains(st.Run, "sha256sum") && strings.Contains(st.Run, "*.deb") && strings.Contains(st.Run, "SHA256SUMS") {
			hashedDeb = true
		}
		if strings.Contains(st.Run, "sign-sha256sums.sh") {
			signedSums = true
		}
		if strings.Contains(st.Run, "gh release create") && strings.Contains(st.Run, "gh release upload") {
			uploadedRelease = true
		}
		if strings.Contains(st.Run, "gh release delete-asset") && strings.Contains(st.Run, "SHA256SUMS.asc") {
			deletedStaleAsc = true
		}
	}
	if !downloadedDeb || !hashedDeb || !signedSums || !uploadedRelease || !deletedStaleAsc {
		t.Errorf("deb-release missing required steps: downloadedDeb=%v hashedDeb=%v signedSums=%v uploadedRelease=%v deletedStaleAsc=%v",
			downloadedDeb, hashedDeb, signedSums, uploadedRelease, deletedStaleAsc)
	}

	clientRel, ok := wf.Jobs["client-release"]
	if !ok {
		t.Fatal("release.yml missing client-release job")
	}
	if !slices.Contains(decodeNeeds(clientRel.Needs), "deb-release") {
		t.Errorf("client-release needs %v must include deb-release so release creation and SHA256SUMS do not race", decodeNeeds(clientRel.Needs))
	}
	var clientDownloadedDeb, clientIncludesDeb, clientSignedSums, clientDeletedStaleAsc bool
	for _, st := range clientRel.Steps {
		if strings.HasPrefix(st.Uses, "actions/download-artifact@") && st.With["pattern"] == "deb-*" {
			clientDownloadedDeb = true
		}
		if strings.Contains(st.Run, "sha256sum") && strings.Contains(st.Run, "*.deb") {
			clientIncludesDeb = true
		}
		if strings.Contains(st.Run, "sign-sha256sums.sh") {
			clientSignedSums = true
		}
		if strings.Contains(st.Run, "gh release delete-asset") && strings.Contains(st.Run, "SHA256SUMS.asc") {
			clientDeletedStaleAsc = true
		}
	}
	if !clientDownloadedDeb || !clientIncludesDeb || !clientSignedSums || !clientDeletedStaleAsc {
		t.Errorf("client-release missing expected deb/signing steps: downloadedDeb=%v includesDeb=%v signedSums=%v deletedStaleAsc=%v",
			clientDownloadedDeb, clientIncludesDeb, clientSignedSums, clientDeletedStaleAsc)
	}
}

func TestReleaseWorkflow_クライアント配布は任意Secrets未設定でも失敗せずENABLE_CLIENT_RELEASEで制御される(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			If    string `yaml:"if"`
			Steps []struct {
				Uses string `yaml:"uses"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse release.yml: %v", err)
	}

	for _, name := range []string{"client-build-linux", "client-build-darwin", "client-build-windows", "client-release"} {
		job, ok := wf.Jobs[name]
		if !ok {
			t.Fatalf("release.yml missing %s job", name)
		}
		if job.If != "vars.ENABLE_CLIENT_RELEASE != 'false'" {
			t.Errorf("%s.if = %q, want %q", name, job.If, "vars.ENABLE_CLIENT_RELEASE != 'false'")
		}
	}

	joinRuns := func(steps []struct {
		Uses string `yaml:"uses"`
		Run  string `yaml:"run"`
	}) (string, bool) {
		var runs []string
		var hasUpload bool
		for _, st := range steps {
			if st.Run != "" {
				runs = append(runs, st.Run)
			}
			if strings.HasPrefix(st.Uses, "actions/upload-artifact@") {
				hasUpload = true
			}
		}
		return strings.Join(runs, "\n"), hasUpload
	}

	linuxRuns, linuxUpload := joinRuns(wf.Jobs["client-build-linux"].Steps)
	if !strings.Contains(linuxRuns, "scripts/package-client.sh") || !linuxUpload {
		t.Errorf("client-build-linux missing package-client.sh or upload-artifact (upload=%v)", linuxUpload)
	}

	darwinRuns, darwinUpload := joinRuns(wf.Jobs["client-build-darwin"].Steps)
	if !darwinUpload {
		t.Errorf("client-build-darwin missing upload-artifact")
	}
	for _, want := range []string{`if [ -n "$MACOS_CERT_P12" ] && [ -n "$MACOS_CERT_PASSWORD" ]`, `if [ -n "$APPLE_ID" ] && [ -n "$APPLE_APP_PASSWORD" ] && [ -n "$APPLE_TEAM_ID" ]`, `shipping unsigned macOS binary`} {
		if !strings.Contains(darwinRuns, want) {
			t.Errorf("client-build-darwin missing optional-secret guard %q", want)
		}
	}

	winRuns, winUpload := joinRuns(wf.Jobs["client-build-windows"].Steps)
	if !winUpload {
		t.Errorf("client-build-windows missing upload-artifact")
	}
	for _, want := range []string{`if ($env:WINDOWS_CERT_PFX -and $env:WINDOWS_CERT_PASSWORD)`, `shipping unsigned Windows binary`} {
		if !strings.Contains(winRuns, want) {
			t.Errorf("client-build-windows missing optional-secret guard %q", want)
		}
	}

	relRuns, _ := joinRuns(wf.Jobs["client-release"].Steps)
	for _, want := range []string{
		"gh release upload",
		"dist/client/*",
		"scripts/push-manifest-repo.sh",
		"HOMEBREW_TAP_TOKEN",
		"SCOOP_BUCKET_TOKEN",
	} {
		if !strings.Contains(relRuns, want) {
			t.Errorf("client-release missing %q", want)
		}
	}

	pushScript, err := os.ReadFile(filepath.Join("..", "scripts", "push-manifest-repo.sh"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(pushScript), "\n")
	foundGuard, hasExit0 := false, false
	for i, line := range lines {
		if strings.TrimSpace(line) != `if [ -z "$token" ]; then` {
			continue
		}
		foundGuard = true
		for _, inner := range lines[i+1:] {
			tr := strings.TrimSpace(inner)
			if tr == "else" || strings.HasPrefix(tr, "elif ") || tr == "fi" {
				break
			}
			if tr == "exit 0" {
				hasExit0 = true
				break
			}
		}
		break
	}
	if !foundGuard || !hasExit0 {
		t.Errorf("scripts/push-manifest-repo.sh must exit 0 inside `if [ -z \"$token\" ]; then ... fi` when token is unset")
	}
}

func TestCI_docsOnlyスキップと必須チェックの構成が正しい(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Needs   yaml.Node         `yaml:"needs"`
			If      string            `yaml:"if"`
			Outputs map[string]string `yaml:"outputs"`
			Steps   []struct {
				ID   string            `yaml:"id"`
				If   string            `yaml:"if"`
				Uses string            `yaml:"uses"`
				With map[string]any    `yaml:"with"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}

	changes, ok := wf.Jobs["changes"]
	if !ok {
		t.Fatal("ci.yml missing changes job")
	}
	if changes.Outputs["docs_only"] != "${{ steps.check.outputs.docs_only }}" {
		t.Errorf("changes.outputs.docs_only = %q, want ${{ steps.check.outputs.docs_only }}", changes.Outputs["docs_only"])
	}
	var hasFullCheckout, runsDocsScript bool
	for _, st := range changes.Steps {
		if strings.HasPrefix(st.Uses, "actions/checkout@") && st.With["fetch-depth"] == 0 {
			hasFullCheckout = true
		}
		if st.ID == "check" && strings.Contains(st.Run, "scripts/ci-docs-only.sh") {
			for _, envKey := range []string{"EVENT_NAME", "PR_BASE", "PR_HEAD", "PUSH_BEFORE", "PUSH_SHA"} {
				if st.Env[envKey] == "" {
					t.Errorf("changes check step missing env %s", envKey)
				}
			}
			runsDocsScript = true
		}
	}
	if !hasFullCheckout {
		t.Errorf("changes job must checkout with fetch-depth: 0 so git diff against base/before works")
	}
	if !runsDocsScript {
		t.Errorf("changes job must invoke scripts/ci-docs-only.sh in step id=check")
	}

	testJob, ok := wf.Jobs["test"]
	if !ok {
		t.Fatal("ci.yml missing test job")
	}
	if !slices.Contains(decodeNeeds(testJob.Needs), "changes") {
		t.Errorf("test.needs = %v, must include changes", decodeNeeds(testJob.Needs))
	}
	if testJob.If != "" {
		t.Errorf("test.if = %q, must stay empty so required check test always reports", testJob.If)
	}
	var hasDocsTestStep, hasVetStep, hasCoverStep, hasRaceStep bool
	for _, st := range testJob.Steps {
		switch {
		case strings.Contains(st.Run, "go test ./scripts/..."):
			if st.If != "needs.changes.outputs.docs_only == 'true'" {
				t.Errorf("scripts-only step if = %q, want needs.changes.outputs.docs_only == 'true'", st.If)
			}
			hasDocsTestStep = true
		case strings.Contains(st.Run, "make vet"):
			if st.If != "needs.changes.outputs.docs_only != 'true'" {
				t.Errorf("make vet step if = %q, want needs.changes.outputs.docs_only != 'true'", st.If)
			}
			hasVetStep = true
		case strings.Contains(st.Run, "make cover"):
			if st.If != "needs.changes.outputs.docs_only != 'true'" {
				t.Errorf("make cover step if = %q, want needs.changes.outputs.docs_only != 'true'", st.If)
			}
			hasCoverStep = true
		case strings.Contains(st.Run, "go test -race ./..."):
			if st.If != "needs.changes.outputs.docs_only != 'true'" {
				t.Errorf("go test -race step if = %q, want needs.changes.outputs.docs_only != 'true'", st.If)
			}
			hasRaceStep = true
		}
	}
	if !hasDocsTestStep || !hasVetStep || !hasCoverStep || !hasRaceStep {
		t.Errorf("test job missing expected steps: docsTest=%v vet=%v cover=%v race=%v",
			hasDocsTestStep, hasVetStep, hasCoverStep, hasRaceStep)
	}

	for _, name := range []string{"web", "lean"} {
		job, ok := wf.Jobs[name]
		if !ok {
			t.Fatalf("ci.yml missing %s job", name)
		}
		if !slices.Contains(decodeNeeds(job.Needs), "changes") {
			t.Errorf("%s.needs = %v, must include changes", name, decodeNeeds(job.Needs))
		}
		if !strings.Contains(job.If, "needs.changes.outputs.docs_only != 'true'") {
			t.Errorf("%s.if = %q, must guard with needs.changes.outputs.docs_only != 'true'", name, job.If)
		}
	}

	debJob, ok := wf.Jobs["deb"]
	if !ok {
		t.Fatal("ci.yml missing deb job")
	}
	debNeeds := decodeNeeds(debJob.Needs)
	for _, req := range []string{"changes", "test", "web"} {
		if !slices.Contains(debNeeds, req) {
			t.Errorf("deb.needs = %v, must include %s", debNeeds, req)
		}
	}
	if !strings.Contains(debJob.If, "success()") || !strings.Contains(debJob.If, "needs.changes.outputs.docs_only != 'true'") {
		t.Errorf("deb.if = %q, must require success() && needs.changes.outputs.docs_only != 'true'", debJob.If)
	}
}

func TestCIDocsOnly_ドキュメントとコードの判定が漏れない(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join(".", "ci-docs-only.sh"))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		files    []string
		wantDocs bool
	}{
		{
			name:     "ルートREADMEのみ",
			files:    []string{"README.md"},
			wantDocs: true,
		},
		{
			name:     "深い階層のMarkdown",
			files:    []string{"web/README.md", "formal/lean/README.md", ".github/PULL_REQUEST_TEMPLATE.md"},
			wantDocs: true,
		},
		{
			name:     "docs配下のMarkdownと画像アセット",
			files:    []string{"docs/api.md", "docs/assets/demo.gif", "docs/assets/logo-dark.svg", "docs/nested/diagram.png"},
			wantDocs: true,
		},
		{
			name:     "LICENSE系ファイル",
			files:    []string{"LICENSE", "LICENSE.txt", "LICENSE-APACHE"},
			wantDocs: true,
		},
		{
			name:     "ISSUE_TEMPLATE配下",
			files:    []string{".github/ISSUE_TEMPLATE/bug_report.yml", ".github/ISSUE_TEMPLATE/config.yml"},
			wantDocs: true,
		},
		{
			name:     "対象ドキュメントの複合変更",
			files:    []string{"README.md", "CHANGELOG.md", "docs/design.md", "docs/assets/branch-home.png", "LICENSE", ".github/ISSUE_TEMPLATE/feature_request.yml"},
			wantDocs: true,
		},
		{
			name:     "Goソースコード変更",
			files:    []string{"internal/domain/branch.go"},
			wantDocs: false,
		},
		{
			name:     "cmdとpkgのGo変更",
			files:    []string{"cmd/db-branch/main.go", "pkg/ext/runtime.go"},
			wantDocs: false,
		},
		{
			name:     "scriptsのGoテストやシェルスクリプト変更",
			files:    []string{"scripts/docs_test.go"},
			wantDocs: false,
		},
		{
			name:     "CI判定スクリプト自体の変更",
			files:    []string{"scripts/ci-docs-only.sh"},
			wantDocs: false,
		},
		{
			name:     "webソースと依存変更",
			files:    []string{"web/src/App.tsx", "web/package.json", "web/package-lock.json"},
			wantDocs: false,
		},
		{
			name:     "Lean証明ファイル変更",
			files:    []string{"formal/lean/Main.lean"},
			wantDocs: false,
		},
		{
			name:     "Leanツールチェーンと検証スクリプト変更",
			files:    []string{"formal/lean/lean-toolchain", "formal/lean/lakefile.toml", "formal/lean/verify.sh", "formal/lean/decision_matrix.json"},
			wantDocs: false,
		},
		{
			name:     "ビルド・パッケージング・API・ワークフロー変更",
			files:    []string{"Makefile"},
			wantDocs: false,
		},
		{
			name:     "OpenAPI定義変更",
			files:    []string{"api/openapi.yaml"},
			wantDocs: false,
		},
		{
			name:     "packaging変更",
			files:    []string{"packaging/nfpm.yaml"},
			wantDocs: false,
		},
		{
			name:     "ciワークフロー変更",
			files:    []string{".github/workflows/ci.yml"},
			wantDocs: false,
		},
		{
			name:     "golangci-lint設定変更",
			files:    []string{".golangci.yml"},
			wantDocs: false,
		},
		{
			name:     "ドキュメントとGoコードの混在",
			files:    []string{"README.md", "docs/api.md", "internal/usecase/branch.go"},
			wantDocs: false,
		},
		{
			name:     "ドキュメントとwebの混在",
			files:    []string{"README.md", "web/src/main.tsx"},
			wantDocs: false,
		},
		{
			name:     "ドキュメントとformalの混在",
			files:    []string{"docs/design.md", "formal/lean/Main.lean"},
			wantDocs: false,
		},
		{
			name:     "ドキュメントとdocs_testの混在",
			files:    []string{"README.md", "scripts/docs_test.go"},
			wantDocs: false,
		},
		{
			name:     "類似名の非ドキュメントを誤認しない",
			files:    []string{"README.md.bak"},
			wantDocs: false,
		},
		{
			name:     "docsプレフィックスだけの別ディレクトリを誤認しない",
			files:    []string{"docs-extra/note.txt"},
			wantDocs: false,
		},
		{
			name:     "LICENSEディレクトリ配下のコードを誤認しない",
			files:    []string{"LICENSE/generator.go"},
			wantDocs: false,
		},
		{
			name:     "サブディレクトリのLICENSEを誤認しない",
			files:    []string{"web/LICENSE"},
			wantDocs: false,
		},
		{
			name:     "空のファイル一覧は安全側でfalse",
			files:    nil,
			wantDocs: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(scriptPath, "--from-stdin")
			cmd.Stdin = strings.NewReader(strings.Join(tc.files, "\n"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("ci-docs-only.sh --from-stdin failed: %v\n%s", err, out)
			}
			want := "docs_only=false"
			if tc.wantDocs {
				want = "docs_only=true"
			}
			if strings.TrimSpace(string(out)) != want {
				t.Errorf("files=%v -> got %q, want %q", tc.files, strings.TrimSpace(string(out)), want)
			}
		})
	}
}

func TestCIDocsOnly_git差分でPRとpushと異常系を安全側に判定する(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join(".", "ci-docs-only.sh"))
	if err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeAndCommit := func(relPath, content, msg string) string {
		t.Helper()
		full := filepath.Join(repo, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", relPath)
		runGit("commit", "-m", msg)
		return runGit("rev-parse", "HEAD")
	}

	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.invalid")

	base0 := writeAndCommit("README.md", "# init\n", "init")
	writeAndCommit("internal/app.go", "package internal\n", "add go file")

	// Branch PR with only docs changed, then advance main with a .go change to verify 3-dot merge-base diff.
	runGit("checkout", "-b", "pr-docs")
	prDocsHead := writeAndCommit("README.md", "# updated\n", "docs: update readme")
	runGit("checkout", "main")
	mainAdvanced := writeAndCommit("internal/other.go", "package internal\n", "feat: other go file")

	// Branch PR with mixed docs + go change.
	runGit("checkout", "-b", "pr-mixed", mainAdvanced)
	writeAndCommit("README.md", "# mixed\n", "docs part")
	prMixedHead := writeAndCommit("web/src/App.tsx", "export {}\n", "web part")

	// Branch PR that renames a .go file into docs/ (must NOT be docs_only).
	runGit("checkout", "-b", "pr-rename", mainAdvanced)
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit("mv", "internal/other.go", "docs/moved.md")
	runGit("commit", "-m", "rename go to md")
	prRenameHead := runGit("rev-parse", "HEAD")

	// Push commits on main: one docs-only, one empty.
	runGit("checkout", "main")
	pushDocsAfter := writeAndCommit("docs/guide.md", "# guide\n", "docs: add guide")
	runGit("commit", "--allow-empty", "-m", "empty commit")
	pushEmptyAfter := runGit("rev-parse", "HEAD")

	runScript := func(extraEnv map[string]string) string {
		t.Helper()
		ghOut := filepath.Join(t.TempDir(), "github_output")
		cmd := exec.Command(scriptPath)
		cmd.Dir = repo
		env := append(os.Environ(), "GITHUB_OUTPUT="+ghOut)
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ci-docs-only.sh failed: %v\nstderr: %s", err, stderr.String())
		}
		ghRaw, err := os.ReadFile(ghOut)
		if err != nil {
			t.Fatalf("read GITHUB_OUTPUT: %v", err)
		}
		gotStdout := strings.TrimSpace(string(out))
		gotOut := strings.TrimSpace(string(ghRaw))
		if gotStdout != gotOut {
			t.Fatalf("stdout %q != GITHUB_OUTPUT %q", gotStdout, gotOut)
		}
		return gotOut
	}

	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "pull_request docs-only even after base advances with code",
			env: map[string]string{
				"EVENT_NAME": "pull_request",
				"PR_BASE":    mainAdvanced,
				"PR_HEAD":    prDocsHead,
			},
			want: "docs_only=true",
		},
		{
			name: "pull_request mixed docs and web",
			env: map[string]string{
				"EVENT_NAME": "pull_request",
				"PR_BASE":    mainAdvanced,
				"PR_HEAD":    prMixedHead,
			},
			want: "docs_only=false",
		},
		{
			name: "pull_request renaming go file to docs/md is not docs_only",
			env: map[string]string{
				"EVENT_NAME": "pull_request",
				"PR_BASE":    mainAdvanced,
				"PR_HEAD":    prRenameHead,
			},
			want: "docs_only=false",
		},
		{
			name: "push docs-only commit",
			env: map[string]string{
				"EVENT_NAME":  "push",
				"PUSH_BEFORE": mainAdvanced,
				"PUSH_SHA":    pushDocsAfter,
			},
			want: "docs_only=true",
		},
		{
			name: "push code commit",
			env: map[string]string{
				"EVENT_NAME":  "push",
				"PUSH_BEFORE": base0,
				"PUSH_SHA":    mainAdvanced,
			},
			want: "docs_only=false",
		},
		{
			name: "push with zero before SHA falls back to false",
			env: map[string]string{
				"EVENT_NAME":  "push",
				"PUSH_BEFORE": "0000000000000000000000000000000000000000",
				"PUSH_SHA":    pushDocsAfter,
			},
			want: "docs_only=false",
		},
		{
			name: "push with missing before SHA falls back to false",
			env: map[string]string{
				"EVENT_NAME":  "push",
				"PUSH_BEFORE": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
				"PUSH_SHA":    pushDocsAfter,
			},
			want: "docs_only=false",
		},
		{
			name: "push empty commit falls back to false",
			env: map[string]string{
				"EVENT_NAME":  "push",
				"PUSH_BEFORE": pushDocsAfter,
				"PUSH_SHA":    pushEmptyAfter,
			},
			want: "docs_only=false",
		},
		{
			name: "unknown event falls back to false",
			env: map[string]string{
				"EVENT_NAME": "workflow_dispatch",
			},
			want: "docs_only=false",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := runScript(tc.env); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLintConfig_gocognitしきい値と新規差分検査と除外設定が正しい(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".golangci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Version string `yaml:"version"`
		Run     struct {
			Tests *bool `yaml:"tests"`
		} `yaml:"run"`
		Linters struct {
			Default  string   `yaml:"default"`
			Enable   []string `yaml:"enable"`
			Settings struct {
				Gocognit struct {
					MinComplexity int `yaml:"min-complexity"`
				} `yaml:"gocognit"`
			} `yaml:"settings"`
			Exclusions struct {
				Generated string   `yaml:"generated"`
				Paths     []string `yaml:"paths"`
			} `yaml:"exclusions"`
		} `yaml:"linters"`
		Issues struct {
			NewFromMergeBase   string `yaml:"new-from-merge-base"`
			MaxIssuesPerLinter *int   `yaml:"max-issues-per-linter"`
			MaxSameIssues      *int   `yaml:"max-same-issues"`
		} `yaml:"issues"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse .golangci.yml: %v", err)
	}
	if cfg.Version != "2" {
		t.Errorf("version = %q, want \"2\"", cfg.Version)
	}
	if cfg.Run.Tests == nil || *cfg.Run.Tests {
		t.Errorf("run.tests = %v, want false", cfg.Run.Tests)
	}
	if cfg.Linters.Default != "none" {
		t.Errorf("linters.default = %q, want \"none\"", cfg.Linters.Default)
	}
	if !slices.Equal(cfg.Linters.Enable, []string{"gocognit"}) {
		t.Errorf("linters.enable = %v, want [gocognit]", cfg.Linters.Enable)
	}
	if cfg.Linters.Settings.Gocognit.MinComplexity != 20 {
		t.Errorf("gocognit.min-complexity = %d, want 20", cfg.Linters.Settings.Gocognit.MinComplexity)
	}
	if cfg.Linters.Exclusions.Generated != "lax" {
		t.Errorf("linters.exclusions.generated = %q, want \"lax\"", cfg.Linters.Exclusions.Generated)
	}
	if !slices.Contains(cfg.Linters.Exclusions.Paths, "^pkg/ext/proto/") {
		t.Errorf("linters.exclusions.paths = %v, must include ^pkg/ext/proto/", cfg.Linters.Exclusions.Paths)
	}
	if cfg.Issues.NewFromMergeBase != "origin/main" {
		t.Errorf("issues.new-from-merge-base = %q, want \"origin/main\"", cfg.Issues.NewFromMergeBase)
	}
	if cfg.Issues.MaxIssuesPerLinter == nil || *cfg.Issues.MaxIssuesPerLinter != 0 {
		t.Errorf("issues.max-issues-per-linter = %v, want 0", cfg.Issues.MaxIssuesPerLinter)
	}
	if cfg.Issues.MaxSameIssues == nil || *cfg.Issues.MaxSameIssues != 0 {
		t.Errorf("issues.max-same-issues = %v, want 0", cfg.Issues.MaxSameIssues)
	}
}

func TestMakefile_lintターゲットでv2のgolangciLintを固定版で実行する(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "GOLANGCI_LINT_VERSION := v2.15.0") {
		t.Errorf("Makefile must pin GOLANGCI_LINT_VERSION := v2.15.0")
	}
	var phonyTargets []string
	var lintRecipe []string
	inLint := false
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, ".PHONY:") {
			phonyTargets = append(phonyTargets, strings.Fields(strings.TrimPrefix(line, ".PHONY:"))...)
		}
		if strings.HasPrefix(line, "lint:") {
			inLint = true
			continue
		}
		if inLint {
			if strings.HasPrefix(line, "\t") {
				lintRecipe = append(lintRecipe, strings.TrimSpace(line))
				continue
			}
			if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			inLint = false
		}
	}
	if !slices.Contains(phonyTargets, "lint") {
		t.Errorf(".PHONY targets %v must include lint", phonyTargets)
	}
	if !strings.Contains(s, "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)") {
		t.Errorf("Makefile must invoke golangci-lint v2 pinned to $(GOLANGCI_LINT_VERSION)")
	}
	joined := strings.Join(lintRecipe, "\n")
	if !strings.Contains(joined, "$(GOLANGCI_LINT) config verify") || !strings.Contains(joined, "$(GOLANGCI_LINT) run") {
		t.Errorf("Makefile lint recipe %v must run config verify and run", lintRecipe)
	}
}

func TestCLAUDE_よく使うコマンドにmakeLintとしきい値を記載する(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "CLAUDE.md"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "make lint") || !strings.Contains(s, "20") {
		t.Errorf("CLAUDE.md must document make lint and complexity threshold 20")
	}
}

func TestCI_lintジョブでdocsOnly時はスキップしGitHub公式ActionのみとmakeLintを使う(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Needs yaml.Node `yaml:"needs"`
			If    string    `yaml:"if"`
			Steps []struct {
				Uses string            `yaml:"uses"`
				With map[string]any    `yaml:"with"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}

	lintJob, ok := wf.Jobs["lint"]
	if !ok {
		t.Fatal("ci.yml missing lint job")
	}
	if !slices.Contains(decodeNeeds(lintJob.Needs), "changes") {
		t.Errorf("lint.needs = %v, must include changes", decodeNeeds(lintJob.Needs))
	}
	wantIf := "success() && needs.changes.outputs.docs_only != 'true'"
	if strings.TrimSpace(lintJob.If) != wantIf {
		t.Errorf("lint.if = %q, want %q", lintJob.If, wantIf)
	}

	var hasFullCheckout, hasSetupGo, hasMakeLint, hasPushFallback bool
	for _, st := range lintJob.Steps {
		if st.Uses != "" && !strings.HasPrefix(st.Uses, "actions/") {
			t.Errorf("lint step uses non-GitHub action %q, blocked by repo actions policy", st.Uses)
		}
		if strings.HasPrefix(st.Uses, "actions/checkout@") && st.With["fetch-depth"] == 0 {
			hasFullCheckout = true
		}
		if strings.HasPrefix(st.Uses, "actions/setup-go@") && st.With["go-version-file"] == "go.mod" {
			hasSetupGo = true
		}
		if strings.Contains(st.Run, "make lint") {
			hasMakeLint = true
		}
		if strings.Contains(st.Run, "git cat-file -e") {
			hasPushFallback = true
		}
	}
	if !hasFullCheckout || !hasSetupGo || !hasMakeLint || !hasPushFallback {
		t.Errorf("lint job missing required steps: fullCheckout=%v setupGo=%v makeLint=%v pushFallback=%v",
			hasFullCheckout, hasSetupGo, hasMakeLint, hasPushFallback)
	}
}

func TestReleaseWorkflow_publishジョブはR2直読みマージ検証付き公開スクリプトを呼ぶ(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, "apt-restore-pool.sh") {
		t.Errorf("release.yml must not restore pool via CDN before publish-apt.py")
	}
	for _, want := range []string{
		`python3 scripts/publish-apt.py dist/apt --key "$APT_KEY" --discontinued scripts/apt-discontinued-packages`,
		"GPG_PASSPHRASE:",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("release.yml missing %q", want)
		}
	}
}
