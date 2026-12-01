//go:build live

package upstream_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func TestLive_PGDG本物のInRelease署名検証と任意マイナー解決(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, err := upstream.NewPGDGClient(&http.Client{Timeout: 30 * time.Second}, []string{"17", "18", "19"})
	if err != nil {
		t.Fatal(err)
	}

	// Archive minor version on ubuntu-24.04
	arts, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.0"}, "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("Resolve postgres@18.0 on 24.04: %v", err)
	}
	if len(arts) != 3 {
		t.Fatalf("want 3 parts, got %+v", arts)
	}

	// Unsupported older minor on ubuntu-26.04 -> reason mentions 18.2
	_, err = c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.0"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrUnsupportedDistro) || !strings.Contains(err.Error(), "18.2") {
		t.Fatalf("postgres@18.0 on 26.04 err = %v", err)
	}

	// Supported minor on ubuntu-26.04
	arts26, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/ubuntu-26.04")
	if err != nil || len(arts26) != 3 {
		t.Fatalf("Resolve postgres@18.2 on 26.04: %v", err)
	}
}

func TestLive_MySQL本物のasc署名検証と任意マイナー解決(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cacheDir := t.TempDir()
	c, err := upstream.NewMySQLClient(&http.Client{Timeout: 2 * time.Minute}, cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	vers, err := c.AvailableVersions(ctx, "8.0")
	if err != nil || len(vers) < 5 {
		t.Fatalf("AvailableVersions(8.0) = %v, %v", vers, err)
	}

	// Resolve 8.0.39 minimal (~60MB) and verify real Oracle .asc signature
	arts, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64", "2.39")
	if err != nil {
		t.Fatalf("Resolve mysql@8.0.39: %v", err)
	}
	if len(arts) != 1 || arts[0].Size == 0 || len(arts[0].SHA256) != 64 {
		t.Fatalf("unexpected artifact: %+v", arts)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, arts[0].SHA256)); err != nil {
		t.Errorf("cached file missing: %v", err)
	}
}
