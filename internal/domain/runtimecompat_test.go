package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestRuntimeIncompatibleError_不足理由と次の対処を含む(t *testing.T) {
	err := &domain.RuntimeIncompatibleError{
		Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.20"},
		Node:    "node2",
		Distro:  "ubuntu-24.04",
		Issues: []domain.CompatIssue{
			{
				Kind:     domain.CompatGLIBC,
				Binary:   "bin/mysqld",
				Library:  "libc.so.6",
				Required: "2.28",
				Host:     "2.27",
			},
			{
				Kind:    domain.CompatMissingLib,
				Binary:  "bin/mysqld",
				Library: "libssl.so.1.1",
				Hint:    "This build uses OpenSSL 1.1, which is not included in Ubuntu 24.04 or newer.",
			},
		},
		Suggestion: "Choose another version in the same major series that supports this host.",
	}

	if !errors.Is(err, domain.ErrRuntimeIncompatible) {
		t.Fatalf("errors.Is(err, ErrRuntimeIncompatible) = false")
	}
	msg := err.Error()
	for _, want := range []string{
		"mysql@5.7.20",
		"node2",
		"ubuntu-24.04",
		"GLIBC_2.28",
		"2.27",
		"libssl.so.1.1",
		"OpenSSL 1.1",
		"Choose another version",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("Error() = %q, want substring %q", msg, want)
		}
	}
}

func TestRuntimeIncompatibleError_最小項目でも読める文を返す(t *testing.T) {
	err := &domain.RuntimeIncompatibleError{
		Runtime: domain.RuntimeRef{Engine: domain.Postgres, Version: "17.2"},
		Issues: []domain.CompatIssue{
			{Kind: domain.CompatGLIBCXX, Binary: "bin/x", Library: "libstdc++.so.6", Required: "3.4.32", Host: "3.4.30"},
			{Kind: domain.CompatCXXABI, Binary: "bin/x", Library: "libstdc++.so.6", Required: "1.3.15", Host: "1.3.13"},
			{Kind: domain.CompatWrongArch, Binary: "bin/x", Required: "EM_AARCH64", Host: "amd64"},
			{Kind: "other", Binary: "bin/x", Library: "libfoo.so"},
		},
	}
	msg := err.Error()
	for _, want := range []string{"postgres@17.2", "GLIBCXX_3.4.32", "CXXABI_1.3.15", "EM_AARCH64", "libfoo.so"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Error() = %q, want %q", msg, want)
		}
	}
	empty := (&domain.RuntimeIncompatibleError{Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}}).Error()
	if !strings.Contains(empty, "mysql@8.4.13") {
		t.Errorf("empty Error() = %q", empty)
	}
}

func TestNewRuntimeInstallResult_成功と失敗を構造化する(t *testing.T) {
	ref := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	okRes := domain.NewRuntimeInstallResult(ref, "n1", nil)
	if okRes.Status != "installed" || okRes.Runtime != ref {
		t.Errorf("okRes = %+v", okRes)
	}

	incompatErr := &domain.RuntimeIncompatibleError{
		Runtime:    ref,
		Distro:     "ubuntu-24.04",
		Issues:     []domain.CompatIssue{{Kind: domain.CompatMissingLib, Binary: "bin/mysqld", Library: "libssl.so.1.1"}},
		Suggestion: domain.DefaultCompatSuggestion,
	}
	failRes := domain.NewRuntimeInstallResult(ref, "n1", incompatErr)
	if failRes.Status != "failed" || failRes.Code != "runtime_incompatible" || len(failRes.Issues) != 1 || len(failRes.Nodes) != 1 || failRes.Nodes[0].Node != "n1" {
		t.Errorf("failRes = %+v", failRes)
	}

	unavailRes := domain.NewRuntimeInstallResult(ref, "n2", domain.ErrRuntimeNotFound)
	if unavailRes.Code != "runtime_unavailable" || len(unavailRes.Nodes) != 1 || unavailRes.Nodes[0].Code != "runtime_unavailable" {
		t.Errorf("unavailRes = %+v", unavailRes)
	}

	if got := domain.ErrorCodeForInstall(domain.ErrRuntimeInstalled); got != "already_exists" {
		t.Errorf("ErrRuntimeInstalled code = %q", got)
	}
	if got := domain.ErrorCodeForInstall(errors.New("disk full")); got != "install_failed" {
		t.Errorf("other err code = %q", got)
	}

	sigErr := &domain.RuntimeInstallError{
		Runtime:    ref,
		Code:       "signature_invalid",
		Suggestion: "Verify upstream signature.",
		Err:        domain.ErrSignatureInvalid,
	}
	if !errors.Is(sigErr, domain.ErrSignatureInvalid) {
		t.Errorf("errors.Is(ErrSignatureInvalid) = false")
	}
	if got := domain.ErrorCodeForInstall(sigErr); got != "signature_invalid" {
		t.Errorf("sigErr code = %q, want signature_invalid", got)
	}
	sigRes := domain.NewRuntimeInstallResult(ref, "n1", sigErr)
	if sigRes.Code != "signature_invalid" || sigRes.Suggestion != "Verify upstream signature." || len(sigRes.Nodes) != 1 || sigRes.Nodes[0].Code != "signature_invalid" {
		t.Errorf("sigRes = %+v", sigRes)
	}

	upErr := &domain.RuntimeInstallError{
		Runtime:    ref,
		Code:       "upstream_unreachable",
		Suggestion: "Check internet access.",
		Err:        domain.ErrUpstreamUnreachable,
	}
	if got := domain.ErrorCodeForInstall(upErr); got != "upstream_unreachable" {
		t.Errorf("upErr code = %q", got)
	}
	dlErr := domain.ErrDownloadFailed
	if got := domain.ErrorCodeForInstall(dlErr); got != "download_failed" {
		t.Errorf("dlErr code = %q", got)
	}

	msgOnly := (&domain.RuntimeInstallError{Code: "upstream_unreachable", Suggestion: "Try later.", Err: domain.ErrUpstreamUnreachable}).Error()
	if !strings.Contains(msgOnly, "Try later.") {
		t.Errorf("msgOnly = %q", msgOnly)
	}
	codeOnly := (&domain.RuntimeInstallError{Code: "signature_invalid"}).Error()
	if codeOnly != "signature_invalid" {
		t.Errorf("codeOnly = %q", codeOnly)
	}
}
