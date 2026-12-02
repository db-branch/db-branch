package domain

import (
	"errors"
	"fmt"
	"strings"
)

// ErrRuntimeIncompatible is returned when an unpacked runtime binary or library
// cannot run on the target host (e.g. newer GLIBC/GLIBCXX/CXXABI or missing shared library).
var ErrRuntimeIncompatible = errors.New("runtime incompatible with host")

// CompatIssueKind classifies why a runtime ELF object cannot run on a host.
type CompatIssueKind string

const (
	CompatGLIBC         CompatIssueKind = "glibc"
	CompatGLIBCXX       CompatIssueKind = "glibcxx"
	CompatCXXABI        CompatIssueKind = "cxxabi"
	CompatMissingLib    CompatIssueKind = "missing_library"
	CompatMissingSymbol CompatIssueKind = "missing_symbol"
	CompatWrongArch     CompatIssueKind = "wrong_arch"
)

// CompatIssue describes one compatibility problem found in an unpacked runtime.
type CompatIssue struct {
	Kind     CompatIssueKind `json:"kind"`
	Binary   string          `json:"binary,omitempty"`
	Library  string          `json:"library,omitempty"`
	Required string          `json:"required,omitempty"`
	Host     string          `json:"host,omitempty"`
	Hint     string          `json:"hint,omitempty"`
}

// Format returns a human-readable English description of issue.
func (issue CompatIssue) Format() string {
	var msg string
	switch issue.Kind {
	case CompatGLIBC:
		msg = formatSymbolVersionIssue("GLIBC", issue)
	case CompatGLIBCXX:
		msg = formatSymbolVersionIssue("GLIBCXX", issue)
	case CompatCXXABI:
		msg = formatSymbolVersionIssue("CXXABI", issue)
	case CompatMissingLib:
		msg = fmt.Sprintf("missing shared library %s", issue.Library)
		if issue.Binary != "" {
			msg = fmt.Sprintf("%s requires %s, which is not found", issue.Binary, issue.Library)
		}
	case CompatMissingSymbol:
		who := issue.Binary
		if who == "" {
			who = "extension"
		}
		prov := issue.Library
		if prov == "" {
			prov = "runtime"
		}
		msg = fmt.Sprintf("%s requires symbol %s, which is not provided by %s", who, issue.Required, prov)
	case CompatWrongArch:
		msg = fmt.Sprintf("%s is built for %s, not %s", issue.Binary, issue.Required, issue.Host)
	default:
		msg = strings.TrimSpace(strings.Join([]string{issue.Binary, issue.Library, issue.Required}, " "))
	}
	if issue.Hint != "" {
		msg += " (" + issue.Hint + ")"
	}
	return msg
}

func formatSymbolVersionIssue(family string, issue CompatIssue) string {
	req := issue.Required
	if !strings.HasPrefix(req, family+"_") {
		req = family + "_" + req
	}
	who := issue.Binary
	if who == "" {
		who = "runtime"
	}
	if issue.Host == "" {
		return fmt.Sprintf("%s requires %s, which is not available on this host", who, req)
	}
	return fmt.Sprintf("%s requires %s or newer, but this host provides %s", who, req, issue.Host)
}

// DefaultCompatSuggestion is shown when a build cannot run on the host.
const DefaultCompatSuggestion = "Choose another version in the same major series that supports this host, or run `db-branch runtime available` to see supported builds."

// RuntimeIncompatibleError reports one or more host compatibility issues for a runtime.
type RuntimeIncompatibleError struct {
	Runtime    RuntimeRef    `json:"runtime"`
	Node       string        `json:"node,omitempty"`
	Distro     string        `json:"distro,omitempty"`
	Issues     []CompatIssue `json:"issues"`
	Suggestion string        `json:"suggestion,omitempty"`
}

// Unwrap allows errors.Is(err, ErrRuntimeIncompatible).
func (e *RuntimeIncompatibleError) Unwrap() error { return ErrRuntimeIncompatible }

// Error formats the runtime, optional node/distro, concrete issues, and next step.
func (e *RuntimeIncompatibleError) Error() string {
	var b strings.Builder
	b.WriteString(e.Runtime.String())
	if e.Node != "" || e.Distro != "" {
		b.WriteString(" (")
		switch {
		case e.Node != "" && e.Distro != "":
			b.WriteString(e.Node + ", " + e.Distro)
		case e.Node != "":
			b.WriteString(e.Node)
		default:
			b.WriteString(e.Distro)
		}
		b.WriteByte(')')
	}
	b.WriteString(" cannot run on this host")
	if len(e.Issues) > 0 {
		parts := make([]string, 0, len(e.Issues))
		for _, issue := range e.Issues {
			parts = append(parts, issue.Format())
		}
		b.WriteString(": ")
		b.WriteString(strings.Join(parts, "; "))
	}
	if e.Suggestion != "" {
		b.WriteString(". ")
		b.WriteString(e.Suggestion)
	}
	return b.String()
}

// NodeInstallFailure records why a runtime install failed on one cluster node.
type NodeInstallFailure struct {
	Node       string        `json:"node"`
	Distro     string        `json:"distro,omitempty"`
	Code       string        `json:"code"`
	Error      string        `json:"error"`
	Issues     []CompatIssue `json:"issues,omitempty"`
	Suggestion string        `json:"suggestion,omitempty"`
}

// RuntimeInstallResult is the structured result of a runtime.install operation.
type RuntimeInstallResult struct {
	Runtime         RuntimeRef           `json:"runtime"`
	Extension       string               `json:"extension,omitempty"`
	Status          string               `json:"status"`
	Preload         []string             `json:"preload,omitempty"`
	RestartRequired []string             `json:"restart_required,omitempty"`
	Code            string               `json:"code,omitempty"`
	Error           string               `json:"error,omitempty"`
	Issues          []CompatIssue        `json:"issues,omitempty"`
	Nodes           []NodeInstallFailure `json:"nodes,omitempty"`
	Suggestion      string               `json:"suggestion,omitempty"`
}

// RuntimeInstallError carries a structured code, optional node/distro, and
// actionable suggestion for non-ELF runtime installation failures (unavailable
// version/OS/arch, signature mismatch, unreachable upstream, download failure).
type RuntimeInstallError struct {
	Runtime    RuntimeRef `json:"runtime"`
	Node       string     `json:"node,omitempty"`
	Distro     string     `json:"distro,omitempty"`
	Code       string     `json:"code"`
	Message    string     `json:"message,omitempty"`
	Suggestion string     `json:"suggestion,omitempty"`
	Err        error      `json:"-"`
}

func (e *RuntimeInstallError) Unwrap() error { return e.Err }

func (e *RuntimeInstallError) Error() string {
	if e.Message != "" {
		if e.Suggestion != "" && !strings.Contains(e.Message, e.Suggestion) {
			return e.Message + ". " + e.Suggestion
		}
		return e.Message
	}
	if e.Err != nil {
		if e.Suggestion != "" {
			return e.Err.Error() + ". " + e.Suggestion
		}
		return e.Err.Error()
	}
	return e.Code
}

// ErrorCodeForInstall returns the machine-readable API error code for an install error.
func ErrorCodeForInstall(err error) string {
	var ie *RuntimeInstallError
	if errors.As(err, &ie) && ie.Code != "" {
		return ie.Code
	}
	switch {
	case errors.Is(err, ErrRuntimeIncompatible):
		return "runtime_incompatible"
	case errors.Is(err, ErrSignatureInvalid):
		return "signature_invalid"
	case errors.Is(err, ErrUpstreamUnreachable):
		return "upstream_unreachable"
	case errors.Is(err, ErrDownloadFailed):
		return "download_failed"
	case errors.Is(err, ErrRuntimeNotFound), errors.Is(err, ErrExtensionNotFound), errors.Is(err, ErrUnsupportedDistro), errors.Is(err, ErrUnsupportedArch):
		return "runtime_unavailable"
	case errors.Is(err, ErrRuntimeInstalled), errors.Is(err, ErrExtensionInstalled):
		return "already_exists"
	default:
		return "install_failed"
	}
}

// NewRuntimeInstallResult converts an install outcome on one node into a
// structured RuntimeInstallResult.
func NewRuntimeInstallResult(ref RuntimeRef, node string, err error) RuntimeInstallResult {
	if err == nil {
		return RuntimeInstallResult{Runtime: ref, Status: "installed"}
	}
	code := ErrorCodeForInstall(err)
	res := RuntimeInstallResult{
		Runtime: ref,
		Status:  "failed",
		Code:    code,
		Error:   err.Error(),
	}
	var incompat *RuntimeIncompatibleError
	if errors.As(err, &incompat) {
		res.Issues = incompat.Issues
		res.Suggestion = incompat.Suggestion
		n := node
		if n == "" {
			n = incompat.Node
		}
		if n != "" || incompat.Distro != "" {
			res.Nodes = []NodeInstallFailure{{
				Node:       n,
				Distro:     incompat.Distro,
				Code:       code,
				Error:      err.Error(),
				Issues:     incompat.Issues,
				Suggestion: incompat.Suggestion,
			}}
		}
		return res
	}
	var ie *RuntimeInstallError
	if errors.As(err, &ie) {
		res.Suggestion = ie.Suggestion
		n := node
		if n == "" {
			n = ie.Node
		}
		if n != "" || ie.Distro != "" {
			res.Nodes = []NodeInstallFailure{{
				Node:       n,
				Distro:     ie.Distro,
				Code:       code,
				Error:      err.Error(),
				Suggestion: ie.Suggestion,
			}}
		}
		return res
	}
	if node != "" {
		res.Nodes = []NodeInstallFailure{{
			Node:  node,
			Code:  code,
			Error: err.Error(),
		}}
	}
	return res
}
