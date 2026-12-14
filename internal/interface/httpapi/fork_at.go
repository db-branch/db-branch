package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

type forkAtPlan struct {
	DryRun   bool   `json:"dry_run"`
	Line     int    `json:"line"`
	Base     string `json:"base"`
	BaseGTID string `json:"base_gtid,omitempty"`
	Replay   int    `json:"replay"`
	GTID     string `json:"gtid"`
}

func validateForkAtInput(in forkBranchJSON) (bool, error) {
	hasAt, hasGTID := in.At != "", in.GTID != ""
	isForkAt := hasAt || hasGTID
	if hasAt && hasGTID {
		return false, fmt.Errorf("%w: specify either at or gtid, not both", ext.ErrInvalid)
	}
	if isForkAt && in.Checkpoint != "" {
		return false, fmt.Errorf("%w: checkpoint cannot be combined with at or gtid", ext.ErrInvalid)
	}
	if !isForkAt {
		switch {
		case in.Before:
			return false, fmt.Errorf("%w: before applies only with gtid", ext.ErrInvalid)
		case in.Line != nil:
			return false, fmt.Errorf("%w: line applies only with at or gtid", ext.ErrInvalid)
		case in.DryRun:
			return false, fmt.Errorf("%w: dry_run applies only with at or gtid", ext.ErrInvalid)
		}
		return false, nil
	}
	if in.Before && !hasGTID {
		return false, fmt.Errorf("%w: before applies only with gtid", ext.ErrInvalid)
	}
	if in.Line != nil && *in.Line < 0 {
		return false, fmt.Errorf("%w: line must be >= 0", ext.ErrInvalid)
	}
	if hasAt {
		if _, err := time.Parse(time.RFC3339, in.At); err != nil {
			return false, fmt.Errorf("%w: at must be RFC 3339, e.g. 2026-11-12T15:30:00Z", ext.ErrInvalid)
		}
	}
	return true, nil
}

func isMySQLBefore80(version string) bool {
	major, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(major)
	return err != nil || n < 8
}

func (s *Server) checkForkAtParent(ctx context.Context, p ext.Principal, parent domain.Branch) error {
	if parent.Runtime.Engine != domain.MySQL {
		return fmt.Errorf("%w: point-in-time fork requires MySQL 8.0 or later (%s is not supported)", domain.ErrFeatureNotSupported, parent.Runtime.Engine)
	}
	if isMySQLBefore80(parent.Runtime.Version) {
		return fmt.Errorf("%w: point-in-time fork requires MySQL 8.0 or later (this branch runs %s)", domain.ErrFeatureNotSupported, parent.Runtime)
	}
	if !parent.Record {
		return fmt.Errorf("%w: branch %s is not recorded (point-in-time fork requires a recorded branch)", domain.ErrConflict, parent.Name)
	}
	if s.Ext.Authorizer != nil {
		if err := s.Ext.Authorizer.Authorize(ctx, p, "ext.history.read", ext.Resource{Kind: "ext", Name: "history"}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) callHistoryForkPlan(w http.ResponseWriter, ctx context.Context, p ext.Principal, source string, in forkBranchJSON) ([]byte, forkAtPlan, bool) {
	h := s.ExtHandlers["history"]
	if h == nil {
		writeError(w, http.StatusConflict, "conflict", "point-in-time fork requires the history module, which is not installed (db-branch module install history)")
		return nil, forkAtPlan{}, false
	}
	stResp, err := h.Serve(ctx, ext.Request{Method: http.MethodGet, Path: "/status", Principal: p})
	if err != nil {
		fail(w, err)
		return nil, forkAtPlan{}, false
	}
	var st struct {
		Capabilities []string `json:"capabilities"`
	}
	if stResp.Status != http.StatusOK || json.Unmarshal(stResp.Body, &st) != nil || !slices.Contains(st.Capabilities, "fork_at") {
		writeError(w, http.StatusConflict, "conflict", "this history module does not support point-in-time fork; update the history module")
		return nil, forkAtPlan{}, false
	}
	planReq, _ := json.Marshal(struct {
		Line   *int   `json:"line,omitempty"`
		GTID   string `json:"gtid,omitempty"`
		Before bool   `json:"before,omitempty"`
		Time   string `json:"time,omitempty"`
	}{Line: in.Line, GTID: in.GTID, Before: in.Before, Time: in.At})
	resp, err := h.Serve(ctx, ext.Request{
		Method:    http.MethodPost,
		Path:      "/branches/" + source + "/fork-plan",
		Body:      planReq,
		Principal: p,
	})
	if err != nil {
		fail(w, err)
		return nil, forkAtPlan{}, false
	}
	if resp.Status != http.StatusOK {
		ct := resp.ContentType
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
		return nil, forkAtPlan{}, false
	}
	var pl forkAtPlan
	if err := json.Unmarshal(resp.Body, &pl); err != nil {
		fail(w, err)
		return nil, forkAtPlan{}, false
	}
	if pl.Base == "" {
		fail(w, fmt.Errorf("history module returned an empty base checkpoint"))
		return nil, forkAtPlan{}, false
	}
	return resp.Body, pl, true
}

func (s *Server) serveForkAtDryRun(w http.ResponseWriter, ctx context.Context, p ext.Principal, source string, in forkBranchJSON) {
	raw, _, ok := s.callHistoryForkPlan(w, ctx, p, source, in)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func encodeForkReplayNote(source string, pl forkAtPlan) string {
	b, _ := json.Marshal(struct {
		V            int    `json:"v"`
		Line         int    `json:"line"`
		Upto         string `json:"upto"`
		BaseGTID     string `json:"base_gtid,omitempty"`
		SourceBranch string `json:"source_branch"`
	}{V: 1, Line: pl.Line, Upto: pl.GTID, BaseGTID: pl.BaseGTID, SourceBranch: source})
	return string(b)
}
