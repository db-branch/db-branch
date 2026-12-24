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

type changelogSection struct {
	heading string
	body    strings.Builder
	subs    map[string]*strings.Builder
}

func parseChangelogSections(t *testing.T, raw string) []*changelogSection {
	t.Helper()
	var sections []*changelogSection
	seenHeadings := map[string]bool{}
	var cur *changelogSection
	var curSub string
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "## [") {
			key := line
			if i := strings.Index(line, "]"); i != -1 {
				key = line[:i+1]
			}
			if seenHeadings[key] {
				t.Errorf("CHANGELOG.md has duplicate release heading %q", line)
			}
			seenHeadings[key] = true
			cur = &changelogSection{heading: line, subs: map[string]*strings.Builder{}}
			sections = append(sections, cur)
			curSub = ""
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "### ") {
			if _, dup := cur.subs[line]; dup {
				t.Errorf("CHANGELOG.md has duplicate subsection %q under %q", line, cur.heading)
			} else {
				cur.subs[line] = &strings.Builder{}
			}
			curSub = line
			continue
		}
		if line != "" {
			cur.body.WriteString(line)
			cur.body.WriteByte('\n')
			if curSub != "" {
				cur.subs[curSub].WriteString(line)
				cur.subs[curSub].WriteByte('\n')
			}
		}
	}
	return sections
}

func assertContainsAll(t *testing.T, label, text string, wants []string, caseInsensitive bool) {
	t.Helper()
	haystack := text
	if caseInsensitive {
		haystack = strings.ToLower(text)
	}
	for _, want := range wants {
		needle := want
		if caseInsensitive {
			needle = strings.ToLower(want)
		}
		if !strings.Contains(haystack, needle) {
			t.Errorf("%s missing %q", label, want)
		}
	}
}

func TestDocs_CHANGELOGはv0_8_2からv0_4_5の見出しとProtocol注意を含みセクション重複がない(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	sections := parseChangelogSections(t, string(raw))

	specs := []struct {
		version          string
		headingRe        *regexp.Regexp
		subWants         map[string][]string
		securityWants    []string
		forbiddenPattern *regexp.Regexp
		forbiddenReason  string
		bodyWants        []string
	}{
		{
			version:   "0.8.2",
			headingRe: regexp.MustCompile(`^## \[0\.8\.2\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Fixed": {
					"publish-apt.py",
					"db-branch init",
					"400 invalid_request",
				},
			},
			bodyWants: []string{"No Raft Protocol change", "41", "0.8.0"},
		},
		{
			version:   "0.8.1",
			headingRe: regexp.MustCompile(`^## \[0\.8\.1\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Changed": {
					"No Raft Protocol change",
					"41",
					"0.8.0",
					"go-sql-driver/mysql",
					"go-sdk",
					"x/crypto",
					"grpc",
				},
			},
		},
		{
			version:          "0.8.0",
			headingRe:        regexp.MustCompile(`^## \[0\.8\.0\] - \d{4}-\d{2}-\d{2}$`),
			forbiddenPattern: regexp.MustCompile(`\b(DISK-QUOTA|AUTO-PAUSE|Phase 1|Phase 2|TODO)\b`),
			forbiddenReason:  "keep internal phase/task tag",
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {
					"Raft Protocol `40` → `41`",
					"set_base_idle_pause",
					"followers first and the leader last",
					"503 cluster_upgrading",
					"0.7.x",
					"disabled by default",
					"auto_pause.idle_after",
					"quota.branch_gb",
					"quota.user_gb",
					"quota.team_gb",
					"quota.hard_limit",
					"refquota",
					"db-branch-auth",
					"0.1.14",
				},
				"### Added": {
					"#204",
					"#205",
					"quota.warn_percent",
					"80",
					"409 quota_exceeded",
					"GET /v1/usage",
					"db-branch usage",
					"/usage",
					"X-Db-Branch-Quota-Warning",
					"quota.warning",
					"quota.exceeded",
					"usage.read",
					"auto_pause.idle_after",
					"auto_pause.check_interval",
					"PATCH /v1/bases/{name}",
					"PATCH /v1/branches/{name}",
					"--idle-pause",
					"--record",
					"db-branch tunnel",
					"wake=true",
					"504 wake_timeout",
					"do not wake paused branches",
					"branch.auto_pause",
					"branch.auto_resume",
					"last_connected_at",
				},
			},
			bodyWants: []string{
				"docs/auto-pause.md",
				"docs/resource-limits.md",
			},
		},
		{
			version:          "0.7.0",
			headingRe:        regexp.MustCompile(`^## \[0\.7\.0\] - \d{4}-\d{2}-\d{2}$`),
			forbiddenPattern: regexp.MustCompile(`(TUNNEL-P1|TUNNEL-P2|HISTORY-FORK-AT|F-11|Phase 2)`),
			forbiddenReason:  "keep internal phase/feature tag",
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {
					"Raft Protocol `39` → `40`",
					"revoke_principal_tunnels",
					"followers first and the leader last",
					"0.6.x",
					"pg_hba.conf",
					"# BEGIN db-branch tunnel",
					"db-branch-tunnel",
					"db-branch-history",
					"db-branch-auth",
					"db-branch-audit",
					"ENABLE_CLIENT_RELEASE",
				},
				"### Added": {
					"db-branch login --oauth",
					"db-branch tunnel",
					"--local-port",
					"--exec",
					"_t_<12hex>",
					"branch.tunnel",
					"tunnel.read",
					"tunnel.revoke",
					"/v1/tunnels",
					"/admin/tunnels",
					"Tunnel",
					"SSLRequest",
					"direct_db_access",
					"console.trusted_proxies",
					"--at",
					"--gtid",
					"--before",
					"--after",
					"--record",
					"--dry-run",
					"fork_branch",
					"Open as new branch",
					"#200",
					"#201",
					"#202",
				},
			},
			bodyWants: []string{
				"docs/client-cli.md",
				"docs/tunnel-reverse-proxy.md",
				"docs/branch-fork.md",
			},
		},
		{
			version:   "0.6.0",
			headingRe: regexp.MustCompile(`^## \[0\.6\.0\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {
					"Raft Protocol `38` → `39`",
					"set_base_config",
					"followers first and the leader last",
					"503 cluster_upgrading",
					"PUT /v1/bases/{name}/config",
					"Protocol `39`",
					"0.5.x",
				},
				"### Added": {
					"config.mysql",
					"config.mariadb",
					"config.postgres",
					"PUT /v1/bases/{name}/config",
					"fixed < profile < engine < base < module",
					"db-branch.override.conf",
					"db-branch config engine",
					"db-branch base config",
					"db-branch branch config show",
					"docs/config-override.md",
					"#195",
				},
				"### Changed": {
					"CHECKPOINT",
					"branch checkpoint",
					"branch fork",
					"branch merge --dry-run",
					"8.2s",
					"2.7s",
					"+1s",
					"warning",
					"#194",
				},
			},
			bodyWants: []string{
				"db-branch-managed",
				"paths",
				"abbreviations",
			},
		},
		{
			version:   "0.5.2",
			headingRe: regexp.MustCompile(`^## \[0\.5\.2\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {
					"No Raft Protocol change",
					"38",
					"Already-running branches",
					"branch.mysql_profile=light",
					"branch.mysql_performance_schema=false",
					"branch.mysql_profile=standard",
					"branch.mysql_performance_schema=true",
					"branch.mysql_overhead_mb",
					"branch.mariadb_overhead_mb",
					"branch.postgres_overhead_mb",
				},
				"### Added": {
					"docs/performance.md",
				},
				"### Changed": {
					"branch.memory_mb",
					"576 MiB",
					"288 MiB",
					"224 MiB",
					"96 MiB",
					"192 MiB",
					"memory_overhead_mb",
					"256 MiB",
					"MemAvailable",
					"503 no_capacity",
					"MALLOC_ARENA_MAX=2",
					"gocognit",
					"make lint",
				},
			},
			bodyWants: []string{
				"20 MySQL",
				"31 PostgreSQL",
				"docs/assets/logo-banner.svg",
			},
		},
		{
			version:   "0.5.1",
			headingRe: regexp.MustCompile(`^## \[0\.5\.1\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Added": {"License expiration visibility in the Web console", "admin-only top banner"},
			},
		},
		{
			version:   "0.5.0",
			headingRe: regexp.MustCompile(`^## \[0\.5\.0\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"Raft Protocol `37` → `38`", "followers first and the leader last", "No downgrade below Protocol `38`"},
				"### Added": {"OAuth 2.1 server for `/v1/mcp`", "consent UI", "MCP access"},
			},
		},
		{
			version:   "0.4.12",
			headingRe: regexp.MustCompile(`^## \[0\.4\.12\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"No Raft Protocol change", "37", "modules to `0.1.10`"},
				"### Fixed": {"set a user field back to false", "reach the modules at once", "Modules page"},
			},
		},
		{
			version:   "0.4.11",
			headingRe: regexp.MustCompile(`^## \[0\.4\.11\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"No Raft Protocol change", "37", "modules stay at `0.1.9`"},
				"### Changed": {"are tabs on the Branch page", "Reset and Delete moved", "Restore here"},
			},
		},
		{
			version:   "0.4.10",
			headingRe: regexp.MustCompile(`^## \[0\.4\.10\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"No Raft Protocol change", "37", "modules need `0.1.9`"},
				"### Fixed": {"not valid no longer stops sign-in", "sso_required", "node_not_found"},
			},
		},
		{
			version:   "0.4.9",
			headingRe: regexp.MustCompile(`^## \[0\.4\.9\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"No Raft Protocol change", "37", "modules stay at `0.1.8`"},
				"### Fixed": {"deleted or disabled", "no longer counts"},
			},
		},
		{
			version:   "0.4.8",
			headingRe: regexp.MustCompile(`^## \[0\.4\.8\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"Protocol `36` → `37`", "followers first and the leader last", "does not take effect", "do not go back", "503 cluster_upgrading"},
				"### Changed": {"priced by people", "Free", "Business only", "audit.fail_closed"},
			},
			bodyWants: []string{"seat_limit", "docs/license-seats.md", "max_nodes"},
		},
		{
			version:   "0.4.7",
			headingRe: regexp.MustCompile(`^## \[0\.4\.7\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"No Raft Protocol change", "36", "module.json", "as `root`", "warning", ".source.json", "410 module_discontinued"},
				"### Removed":    {"anon", "greenmask", "greenmask-mysql", "masking", "diff", "pkg/ext"},
				"### Deprecated": {"410 module_discontinued", "(discontinued)", "db-branch module remove"},
				"### Fixed":      {"docs/license-lockout.md", "restart loop", "An invalid or expired license"},
			},
			securityWants:    []string{"administrator", "`db-branch` service user", "as `root`", "module.json", "isolated", ".source.json", "manifest.json"},
			forbiddenPattern: regexp.MustCompile(`(?i)(\\!|\b(from|to)\s+program\b|\bcopy\b[^.\n]*\bprogram\b|meta-command|` + "`system`" + `)`),
			bodyWants:        []string{"POST /v1/bases/{name}/sql", "base create --dump", "db-branch-proxysql", "docs/modules.md"},
		},
		{
			version:   "0.4.6",
			headingRe: regexp.MustCompile(`^## \[0\.4\.6\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"Protocol `33` → `36`", "Protocol `34`", "Protocol `35`", "Protocol `36`", "503 cluster_upgrading"},
			},
			bodyWants: []string{"RT-MODCLUSTER", "PG-EXT", "mariadb@", "FormatDSN"},
		},
		{
			version:   "0.4.5",
			headingRe: regexp.MustCompile(`^## \[0\.4\.5\] - \d{4}-\d{2}-\d{2}$`),
			subWants: map[string][]string{
				"### Upgrade notes (read before upgrading)": {"Protocol `32` → `33`", "Protocol `33`", "runtime_unavailable"},
			},
			bodyWants: []string{"RT-ANYVER", "RT-ELF", "db-branch-proxysql", "OFFLINE_HARD", "branch history", "restore_dry_run", "GA-AUDIT", "GA-AUTH", "SHA256SUMS"},
		},
	}

	if len(sections) < len(specs)+2 || sections[0].heading != "## [Unreleased]" {
		var headings []string
		for _, sec := range sections {
			headings = append(headings, sec.heading)
		}
		t.Fatalf("CHANGELOG.md must start with ## [Unreleased] followed by %d+ releases; got %v", len(specs)+1, headings)
	}
	// ## [Unreleased] may hold the changes after the last release; the
	// release commit moves them into the new version's section.

	for i, s := range specs {
		sec := sections[i+1]
		if !s.headingRe.MatchString(sec.heading) {
			t.Fatalf("CHANGELOG.md section[%d] = %q, want [%s] heading", i+1, sec.heading, s.version)
		}
		for sub, wants := range s.subWants {
			var subText string
			if sb := sec.subs[sub]; sb != nil {
				subText = sb.String()
			}
			assertContainsAll(t, "CHANGELOG.md ["+s.version+"] "+sub, subText, wants, false)
		}
		if len(s.securityWants) > 0 {
			var secText string
			if sb := sec.subs["### Security"]; sb != nil {
				secText = sb.String()
			}
			assertContainsAll(t, "CHANGELOG.md ["+s.version+"] ### Security", secText, s.securityWants, true)
		}
		body := sec.body.String()
		if s.forbiddenPattern != nil {
			if m := s.forbiddenPattern.FindString(body); m != "" {
				reason := s.forbiddenReason
				if reason == "" {
					reason = "disclose attack detail"
				}
				t.Errorf("CHANGELOG.md [%s] must not %s %q", s.version, reason, m)
			}
		}
		assertContainsAll(t, "CHANGELOG.md ["+s.version+"]", body, s.bodyWants, false)
		if s.version == "0.4.7" {
			var fixedText string
			if fb := sec.subs["### Fixed"]; fb != nil {
				fixedText = fb.String()
			}
			if n := strings.Count(fixedText, "An invalid or expired license"); n != 1 {
				t.Errorf("CHANGELOG.md [0.4.7] ### Fixed has %d lockout entries, want 1 (deduplicated)", n)
			}
			if strings.Contains(body, "db-branch-fsx") {
				t.Errorf("CHANGELOG.md [0.4.7] must not list db-branch-fsx as discontinued")
			}
		}
	}
	if !strings.HasPrefix(sections[len(specs)+1].heading, "## [0.4.4] - ") {
		t.Errorf("CHANGELOG.md [0.4.5] must appear immediately before ## [0.4.4]; got %q", sections[len(specs)+1].heading)
	}
}
