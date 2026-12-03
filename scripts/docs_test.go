package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func repoFilesForDocCheck(t *testing.T) []string {
	t.Helper()
	files := []string{
		filepath.Join("..", "README.md"),
		filepath.Join("..", "SECURITY.md"),
		filepath.Join("..", "SUPPORT.md"),
		filepath.Join("..", "CHANGELOG.md"),
		filepath.Join("..", "CONTRIBUTING.md"),
		filepath.Join("..", "CODE_OF_CONDUCT.md"),
	}
	docs, err := filepath.Glob(filepath.Join("..", "docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, docs...)
	return files
}

func TestDocs_相対リンク切れが存在しない(t *testing.T) {
	mdLink := regexp.MustCompile(`!?\[[^\]]*\]\(([^)]+)\)`)
	lineAnchor := regexp.MustCompile(`^L(\d+)(?:-L(\d+))?$`)

	for _, f := range repoFilesForDocCheck(t) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(f)
		inFence := false
		for lineNo, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") {
				inFence = !inFence
				continue
			}
			if inFence {
				continue
			}
			for _, m := range mdLink.FindAllStringSubmatch(line, -1) {
				target := strings.TrimSpace(m[1])
				if target == "" || strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
					strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "#") {
					continue
				}
				pathPart, anchor, _ := strings.Cut(target, "#")
				resolved := filepath.Join(dir, pathPart)
				info, err := os.Stat(resolved)
				if err != nil {
					t.Errorf("%s:%d broken relative link %q (%v)", filepath.ToSlash(f), lineNo+1, target, err)
					continue
				}
				if anchor != "" && !info.IsDir() {
					if lm := lineAnchor.FindStringSubmatch(anchor); lm != nil {
						targetRaw, err := os.ReadFile(resolved)
						if err != nil {
							t.Errorf("%s:%d cannot read link target %q: %v", filepath.ToSlash(f), lineNo+1, target, err)
							continue
						}
						lines := len(strings.Split(string(targetRaw), "\n"))
						for _, g := range lm[1:] {
							if g == "" {
								continue
							}
							var n int
							for _, ch := range g {
								n = n*10 + int(ch-'0')
							}
							if n > lines {
								t.Errorf("%s:%d line anchor %q exceeds %s line count (%d)", filepath.ToSlash(f), lineNo+1, target, pathPart, lines)
							}
						}
					}
				}
			}
		}
	}
}

func TestDocs_README索引がdocs配下の全ファイルを網羅する(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "docs", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(readme)
	entries, err := os.ReadDir(filepath.Join("..", "docs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || e.Name() == "README.md" {
			continue
		}
		if !strings.Contains(content, "("+e.Name()+")") {
			t.Errorf("docs/README.md does not index docs/%s", e.Name())
		}
	}
}

func TestDocs_SECURITYとHTTPAPIコメントがdbBranchAdminを正しく記載する(t *testing.T) {
	sec, err := os.ReadFile(filepath.Join("..", "SECURITY.md"))
	if err != nil {
		t.Fatal(err)
	}
	secText := string(sec)
	if !strings.Contains(secText, "`db-branch-admin`") {
		t.Errorf("SECURITY.md must name `db-branch-admin` as the trusted group")
	}
	oldOutOfScope := regexp.MustCompile("(?i)out of scope:[^.]*`?db-branch`?\\s+group")
	if oldOutOfScope.MatchString(secText) {
		t.Errorf("SECURITY.md still lists `db-branch` group as out of scope / trusted")
	}
	if strings.Contains(strings.ToLower(secText), "in beta") {
		t.Errorf("SECURITY.md still says db-branch is in Beta")
	}

	for _, rel := range []string{
		filepath.Join("..", "internal", "interface", "httpapi", "access.go"),
		filepath.Join("..", "internal", "interface", "httpapi", "misc.go"),
	} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "in the db-branch group") || strings.Contains(string(raw), "// db-branch group") {
			t.Errorf("%s still references old `db-branch group` instead of `db-branch-admin group`", rel)
		}
	}
}

func TestDocs_OpenAPIバージョン1_0_0とGA表記が整合する(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Info struct {
			Version string `yaml:"version"`
		} `yaml:"info"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Info.Version != "1.0.0" {
		t.Errorf("api/openapi.yaml info.version = %q, want 1.0.0", spec.Info.Version)
	}

	checks := []struct {
		path string
		bad  []string
	}{
		{filepath.Join("..", "README.md"), []string{"Status: Beta", "現在は Beta"}},
		{filepath.Join("..", "SUPPORT.md"), []string{"Beta project"}},
		{filepath.Join("..", "CHANGELOG.md"), []string{"Until then (Beta)"}},
		{filepath.Join("..", "docs", "design.md"), []string{
			"ステータス: Draft", "ed25519 で署名", "full_page_writes=off", "--from-dump", "`[zfs] arc_max`",
			`\n- `, // Guard against literal two-character `\n` left inside Markdown prose.
			"Debian 12",
		}},
		{filepath.Join("..", "docs", "api.md"), []string{"ステータス: Draft", "GET /v1/healthz", "/v1/runtimes/import", "`GET` | `/v1/cluster/nodes`", "`If-Match`", "`Idempotency-Key`", "`X-DB-Branch-Index`"}},
		{filepath.Join("..", "docs", "cluster-plan.md"), []string{"Suggests: proxysql"}},
		{filepath.Join("..", "docs", "roadmap.md"), []string{"v0.3.1 (Beta)"}},
		{filepath.Join("..", "docs", "runtime-modules-standard.md"), []string{"docs/security-review.md"}},
		{filepath.Join("..", "docs", "checkpoints.md"), []string{"復元の前の自動チェックポイントだけは、サーバーを止めてから取る", "checkpointing"}},
	}
	for _, c := range checks {
		data, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		for _, bad := range c.bad {
			if strings.Contains(s, bad) {
				t.Errorf("%s still contains stale text %q", c.path, bad)
			}
		}
	}
}

func TestDocs_READMEの署名鍵指紋がaptSigningKeyFprと一致しビルド手順を含む(t *testing.T) {
	fprRaw, err := os.ReadFile(filepath.Join("..", "packaging", "apt-signing-key.fpr"))
	if err != nil {
		t.Fatal(err)
	}
	wantFpr := strings.TrimSpace(string(fprRaw))
	if !regexp.MustCompile(`^[0-9A-F]{40}$`).MatchString(wantFpr) {
		t.Fatalf("packaging/apt-signing-key.fpr = %q, want 40 uppercase hex chars", wantFpr)
	}

	readmeRaw, err := os.ReadFile(filepath.Join("..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readme := string(readmeRaw)

	if !strings.Contains(readme, wantFpr) {
		t.Errorf("README.md does not contain signing key fingerprint %s from packaging/apt-signing-key.fpr", wantFpr)
	}
	foundFprs := regexp.MustCompile(`\b[0-9A-F]{40}\b`).FindAllString(readme, -1)
	if len(foundFprs) == 0 {
		t.Errorf("README.md contains no 40-char hex fingerprint")
	}
	for _, got := range foundFprs {
		if got != wantFpr {
			t.Errorf("README.md contains mismatched fingerprint %s, want %s (packaging/apt-signing-key.fpr)", got, wantFpr)
		}
	}

	for _, want := range []string{
		"gpg --show-keys",
		"sha256sum -c",
		"### Build from source",
		"make build",
		"make deb-oss",
		"sudo apt install ./dist/",
	} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md missing expected content %q", want)
		}
	}
}

func TestDocs_CHANGELOGはv0_4_6とv0_4_5の見出しとProtocol注意を含みセクション重複がない(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	v046DateRe := regexp.MustCompile(`^## \[0\.4\.6\] - \d{4}-\d{2}-\d{2}$`)
	releaseDateRe := regexp.MustCompile(`^## \[0\.4\.5\] - \d{4}-\d{2}-\d{2}$`)
	var releases []string
	var currentRelease, currentSub string
	seenSub := map[string]bool{}
	var v046Body, v046UpgradeNotes strings.Builder
	var v045Body, v045UpgradeNotes strings.Builder

	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "## [") {
			releases = append(releases, line)
			currentRelease = line
			currentSub = ""
			seenSub = map[string]bool{}
			continue
		}
		if strings.HasPrefix(line, "### ") {
			if seenSub[line] {
				t.Errorf("CHANGELOG.md has duplicate subsection %q under %q", line, currentRelease)
			}
			seenSub[line] = true
			currentSub = line
		}
		if v046DateRe.MatchString(line) || (currentRelease != "" && v046DateRe.MatchString(currentRelease)) {
			v046Body.WriteString(line)
			v046Body.WriteByte('\n')
			if currentSub == "### Upgrade notes (read before upgrading)" {
				v046UpgradeNotes.WriteString(line)
				v046UpgradeNotes.WriteByte('\n')
			}
		}
		if releaseDateRe.MatchString(line) || (currentRelease != "" && releaseDateRe.MatchString(currentRelease)) {
			v045Body.WriteString(line)
			v045Body.WriteByte('\n')
			if currentSub == "### Upgrade notes (read before upgrading)" {
				v045UpgradeNotes.WriteString(line)
				v045UpgradeNotes.WriteByte('\n')
			}
		}
	}

	v046Idx, v045Idx := -1, -1
	for i, r := range releases {
		if v046DateRe.MatchString(r) {
			if v046Idx != -1 {
				t.Errorf("CHANGELOG.md has duplicate [0.4.6] release heading: %q", r)
			}
			v046Idx = i
		}
		if releaseDateRe.MatchString(r) {
			if v045Idx != -1 {
				t.Errorf("CHANGELOG.md has duplicate [0.4.5] release heading: %q", r)
			}
			v045Idx = i
		}
	}
	if v046Idx == -1 {
		t.Fatalf("CHANGELOG.md missing release heading matching `## [0.4.6] - YYYY-MM-DD`; got %v", releases)
	}
	if v046Idx < 1 || releases[v046Idx-1] != "## [Unreleased]" {
		t.Errorf("CHANGELOG.md [0.4.6] must appear immediately after ## [Unreleased]; got order %v", releases)
	}
	if v045Idx == -1 {
		t.Fatalf("CHANGELOG.md missing release heading matching `## [0.4.5] - YYYY-MM-DD`; got %v", releases)
	}
	if v045Idx != v046Idx+1 {
		t.Errorf("CHANGELOG.md [0.4.6] must appear immediately before ## [0.4.5]; got order %v", releases)
	}
	if v045Idx+1 >= len(releases) || !strings.HasPrefix(releases[v045Idx+1], "## [0.4.4] - ") {
		t.Errorf("CHANGELOG.md [0.4.5] must appear immediately before ## [0.4.4]; got order %v", releases)
	}

	v046Notes := v046UpgradeNotes.String()
	for _, want := range []string{"Protocol `33` → `36`", "Protocol `34`", "Protocol `35`", "Protocol `36`", "503 cluster_upgrading"} {
		if !strings.Contains(v046Notes, want) {
			t.Errorf("CHANGELOG.md [0.4.6] Upgrade notes missing %q", want)
		}
	}
	for _, want := range []string{"RT-MODCLUSTER", "PG-EXT", "mariadb@", "FormatDSN"} {
		if !strings.Contains(v046Body.String(), want) {
			t.Errorf("CHANGELOG.md [0.4.6] missing expected content %q", want)
		}
	}

	upgradeNotes := v045UpgradeNotes.String()
	for _, want := range []string{"Protocol `32` → `33`", "Protocol `33`", "runtime_unavailable"} {
		if !strings.Contains(upgradeNotes, want) {
			t.Errorf("CHANGELOG.md [0.4.5] Upgrade notes missing %q", want)
		}
	}

	body := v045Body.String()
	for _, want := range []string{
		"RT-ANYVER",
		"RT-ELF",
		"db-branch-proxysql",
		"OFFLINE_HARD",
		"branch history",
		"restore_dry_run",
		"GA-AUDIT",
		"GA-AUTH",
		"SHA256SUMS",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("CHANGELOG.md [0.4.5] missing expected content %q", want)
		}
	}
}
