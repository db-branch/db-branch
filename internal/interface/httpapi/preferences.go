package httpapi

import (
	"context"
	"maps"
	"net/http"
	"slices"
)

// Languages the console speaks ("" follows the browser).
var Languages = []string{"en", "ja"}

func prefScope(principal string) string { return "pref:" + principal }

func (s *Server) preferences(ctx context.Context, principal string) map[string]string {
	if s.Preferences == nil || principal == "" {
		return nil
	}
	v, err := s.Preferences.GetSettings(ctx, prefScope(principal))
	if err != nil {
		return nil
	}
	return v
}

// language is the principal's chosen language ("" when none or unknown).
func (s *Server) language(ctx context.Context, principal string) string {
	return s.preferences(ctx, principal)["language"]
}

func (s *Server) getPreferences(w http.ResponseWriter, r *http.Request) {
	if s.Preferences == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "preferences are not available on this node")
		return
	}
	v := s.preferences(r.Context(), principalOf(r).ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"language":        v["language"],
		"languages":       Languages,
		"admin_tour_seen": v["admin_tour_seen"] == "1",
		"tour_seen":       v["tour_seen"] == "1",
	})
}

func (s *Server) putPreferences(w http.ResponseWriter, r *http.Request) {
	if s.Preferences == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "preferences are not available on this node")
		return
	}
	var in struct {
		Language      *string `json:"language"`
		AdminTourSeen *bool   `json:"admin_tour_seen"`
		TourSeen      *bool   `json:"tour_seen"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Language == nil && in.AdminTourSeen == nil && in.TourSeen == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "nothing to change: send language, admin_tour_seen, or tour_seen")
		return
	}
	if in.Language != nil && *in.Language != "" && !slices.Contains(Languages, *in.Language) {
		writeError(w, http.StatusBadRequest, "invalid_request", "language: one of en, ja, or empty to follow the browser")
		return
	}
	scope := prefScope(principalOf(r).ID)
	s.prefMu.Lock()
	defer s.prefMu.Unlock()
	cur, err := s.Preferences.GetSettings(r.Context(), scope)
	if err != nil {
		fail(w, err)
		return
	}
	next := maps.Clone(cur)
	if next == nil {
		next = map[string]string{}
	}
	if in.Language != nil {
		next["language"] = *in.Language
	}
	setFlag := func(key string, v *bool) {
		if v == nil {
			return
		}
		if *v {
			next[key] = "1"
		} else {
			delete(next, key)
		}
	}
	setFlag("admin_tour_seen", in.AdminTourSeen)
	setFlag("tour_seen", in.TourSeen)
	if err := s.Preferences.PutSettings(r.Context(), scope, next); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"language":        next["language"],
		"admin_tour_seen": next["admin_tour_seen"] == "1",
		"tour_seen":       next["tour_seen"] == "1",
	})
}
