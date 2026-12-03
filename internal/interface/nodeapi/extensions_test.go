package nodeapi_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/clusterpki"
	"github.com/db-branch/db-branch/internal/interface/nodeapi"
)

func TestExtensionEndpoints_ピア取得とメタ解決(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	wantArts := []domain.Artifact{{URL: "https://apt.postgresql.org/vec.deb", SHA256: "abc", Size: 7, Arch: "amd64"}}

	var resolveErr error
	var artifactErr error
	s := &nodeapi.Server{
		Store: &fakeStore{leader: true},
		CA:    ca,
		ExtensionArtifact: func(_ context.Context, ref domain.RuntimeRef, extName, arch string, part int) (io.ReadCloser, error) {
			if artifactErr != nil {
				return nil, artifactErr
			}
			if ref != pg18 || extName != "pgvector" || arch != "amd64/ubuntu-24.04" || part != 0 {
				return nil, domain.ErrExtensionNotFound
			}
			return io.NopCloser(strings.NewReader("debdata")), nil
		},
		ResolveExtension: func(_ context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
			if resolveErr != nil {
				return nil, "", resolveErr
			}
			if ref != pg18 || extName != "pgvector" || platform != "amd64/ubuntu-24.04" {
				return nil, "", domain.ErrExtensionNotFound
			}
			return wantArts, "0.8.2", nil
		},
	}

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, asMember(r))
	}))
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "https://")
	c := nodeapi.NewClient(&tls.Config{InsecureSkipVerify: true})

	arts, ver, err := c.ResolveExtension(context.Background(), addr, pg18, "pgvector", "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("ResolveExtension: %v", err)
	}
	if ver != "0.8.2" || !reflect.DeepEqual(arts, wantArts) {
		t.Fatalf("ResolveExtension = (%v, %q)", arts, ver)
	}

	rc, err := c.OpenExtensionArtifact(context.Background(), addr, pg18, "pgvector", "amd64/ubuntu-24.04", 0)
	if err != nil {
		t.Fatalf("OpenExtensionArtifact: %v", err)
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if string(body) != "debdata" {
		t.Fatalf("artifact body = %q", body)
	}

	// Sentinel errors preserved across nodeapi.
	for _, want := range []error{domain.ErrExtensionNotFound, domain.ErrInvalidExtension, domain.ErrUpstreamUnreachable, domain.ErrRuntimeNotFound} {
		resolveErr = want
		if _, _, err := c.ResolveExtension(context.Background(), addr, pg18, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, want) {
			t.Fatalf("err = %v, want errors.Is(_, %v)", err, want)
		}
	}
	resolveErr = nil

	artifactErr = domain.ErrExtensionNotFound
	if _, err := c.OpenExtensionArtifact(context.Background(), addr, pg18, "pgvector", "amd64/ubuntu-24.04", 0); err == nil {
		t.Fatal("expected error for missing extension artifact")
	}
	artifactErr = errors.New("io boom")
	if _, err := c.OpenExtensionArtifact(context.Background(), addr, pg18, "pgvector", "amd64/ubuntu-24.04", 0); err == nil {
		t.Fatal("expected 500 error")
	}

	// Bad runtime / empty route on older leader returns ErrUnsupported on 404.
	rBad := asMember(httptest.NewRequest("GET", "/internal/v1/extensions/postgres/latest/pgvector/meta", nil))
	wBad := httptest.NewRecorder()
	s.Handler().ServeHTTP(wBad, rBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("bad version status = %d", wBad.Code)
	}
	rBadArt := asMember(httptest.NewRequest("GET", "/internal/v1/extensions/postgres/latest/pgvector", nil))
	wBadArt := httptest.NewRecorder()
	s.Handler().ServeHTTP(wBadArt, rBadArt)
	if wBadArt.Code != http.StatusBadRequest {
		t.Fatalf("bad version artifact status = %d", wBadArt.Code)
	}
	sNoExt := &nodeapi.Server{Store: &fakeStore{leader: true}, CA: ca}
	tsOld := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sNoExt.Handler().ServeHTTP(w, asMember(r))
	}))
	defer tsOld.Close()
	if _, _, err := c.ResolveExtension(context.Background(), strings.TrimPrefix(tsOld.URL, "https://"), pg18, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("older leader err = %v, want ErrUnsupported", err)
	}
}
