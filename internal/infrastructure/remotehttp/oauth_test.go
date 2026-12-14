package remotehttp_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/infrastructure/remotehttp"
)

func TestBuildTLSConfig_およびOAuthリクエストヘルパが動作しエラーを正しく分類する(t *testing.T) {
	ctx := context.Background()
	cert1, _, fp1 := makeSelfSignedCert(t, []string{"127.0.0.1"}, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))

	if _, err := remotehttp.BuildTLSConfig("http://insecure", "", ""); err == nil {
		t.Error("BuildTLSConfig should reject http URL")
	}
	cfg, err := remotehttp.BuildTLSConfig("https://127.0.0.1:7080", "", fp1)
	if err != nil || cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("BuildTLSConfig = (%+v, %v)", cfg, err)
	}

	srv := startTLSServer(t, cert1, tls.VersionTLS13, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/register":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"client_id":"oc_1"}`))
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			if r.PostFormValue("grant_type") == "bad" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"expired code"}`))
				return
			}
			if r.PostFormValue("grant_type") == "empty_desc" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"dbbo_x"}`))
		case "/oauth/revoke":
			w.WriteHeader(http.StatusNoContent)
		case "/redirect":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/apierr":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"nope"}}`))
		case "/plain":
			w.WriteHeader(http.StatusInternalServerError)
		case "/wrongct":
			_, _ = w.Write([]byte(`ok`))
		}
	}))

	opts := remotehttp.Options{URL: srv.URL, PinnedSHA256: fp1}
	var regOut map[string]string
	if err := remotehttp.DoUnauthenticatedJSON(ctx, opts, "POST", "/oauth/register", map[string]any{"client_name": "x"}, &regOut); err != nil || regOut["client_id"] != "oc_1" {
		t.Fatalf("DoUnauthenticatedJSON = (%v, %v)", regOut, err)
	}
	if err := remotehttp.DoUnauthenticatedJSON(ctx, remotehttp.Options{URL: "http://bad"}, "POST", "/x", nil, nil); err == nil {
		t.Error("invalid URL should fail")
	}
	if err := remotehttp.DoUnauthenticatedJSON(ctx, opts, "GET", "/redirect", nil, nil); err == nil {
		t.Error("redirect should be rejected")
	}
	if err := remotehttp.DoUnauthenticatedJSON(ctx, opts, "GET", "/wrongct", nil, &regOut); err == nil {
		t.Error("non-json content-type should fail")
	}

	var tokOut map[string]string
	if err := remotehttp.PostForm(ctx, opts, "/oauth/token", url.Values{"grant_type": {"authorization_code"}}, &tokOut); err != nil || tokOut["access_token"] != "dbbo_x" {
		t.Fatalf("PostForm = (%v, %v)", tokOut, err)
	}
	if err := remotehttp.PostForm(ctx, opts, "/oauth/revoke", url.Values{"token": {"t"}}, nil); err != nil {
		t.Fatalf("PostForm 204 = %v", err)
	}

	var apiErr *remotehttp.APIError
	if err := remotehttp.PostForm(ctx, opts, "/oauth/token", url.Values{"grant_type": {"bad"}}, &tokOut); !errors.As(err, &apiErr) || apiErr.Code != "invalid_grant" || apiErr.Message != "expired code" {
		t.Errorf("OAuth error = %v", err)
	}
	if err := remotehttp.PostForm(ctx, opts, "/oauth/token", url.Values{"grant_type": {"empty_desc"}}, &tokOut); !errors.As(err, &apiErr) || apiErr.Code != "invalid_client" {
		t.Errorf("OAuth error no desc = %v", err)
	}
	if err := remotehttp.DoUnauthenticatedJSON(ctx, opts, "GET", "/apierr", nil, nil); !errors.As(err, &apiErr) || apiErr.Code != "forbidden" {
		t.Errorf("API error = %v", err)
	}
	if err := remotehttp.DoUnauthenticatedJSON(ctx, opts, "GET", "/plain", nil, nil); !errors.As(err, &apiErr) || apiErr.Code != "http_500" {
		t.Errorf("plain 500 = %v", err)
	}
	if err := remotehttp.PostForm(ctx, remotehttp.Options{URL: "http://bad"}, "/x", url.Values{}, nil); err == nil {
		t.Error("PostForm invalid URL should fail")
	}
}
