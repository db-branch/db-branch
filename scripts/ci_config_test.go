package scripts_test

import (
	"os"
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

	decodeNeeds := func(n yaml.Node) []string {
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
