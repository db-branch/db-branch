GOARCH  ?= $(shell go env GOARCH)
# Tagged builds use the tag; development builds sort by build time so a newer
# .deb always upgrades an older one. Computed once per make run (:=), so every
# package of one build shares it.
ifndef VERSION
VERSION := $(shell git describe --tags --exact-match --match 'v*' 2>/dev/null | sed 's/^v//' | grep . || echo "0.0.0~dev$$(date -u +%Y%m%d%H%M%S).$$(git rev-parse --short HEAD)")
endif
LDFLAGS := -s -w -X main.version=$(VERSION)
COVER_MIN := 95
GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
LINT_ARGS ?=

.PHONY: all build client-build client-release-archives test cover vet lint integration deb deb-oss deb-proxysql apt-repo clean web web-test demo

all: vet cover build

# Builds the standalone cross-platform client CLI (no server/web dependencies).
CLIENT_GOOS := $(or $(GOOS),$(shell go env GOOS))
client-build:
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=$(CLIENT_GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags '$(LDFLAGS)' \
		-o bin/db-branch-client$(if $(filter windows,$(CLIENT_GOOS)),.exe,) ./cmd/db-branch-client

# Packages client CLI release archives and SHA256SUMS into dist/client/.
client-release-archives:
	@rm -rf dist/client && mkdir -p dist/client
	@for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do \
		os=$${target%/*}; arch=$${target#*/}; \
		scripts/package-client.sh "$(VERSION)" "$$os" "$$arch" dist/client; \
	done
	@cd dist/client && (command -v sha256sum >/dev/null && sha256sum *.tar.gz *.zip || shasum -a 256 *.tar.gz *.zip) > SHA256SUMS

# Builds the console into web/dist, which build embeds. Needs Node.js.
web:
	cd web && npm ci --no-audit --no-fund && npm run build
	touch web/dist/.gitkeep

web-test:
	cd web && npm ci --no-audit --no-fund && npm test

# The static demo console (fake agent in the browser, for demo.db-branch.com) -> web/dist-demo. See web/demo-worker.
demo:
	cd web && npm ci --no-audit --no-fund && npm run build:demo

# TAGS=dev builds in the development licence root key (test licences only).
TAGS ?=

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -tags '$(TAGS)' -ldflags '$(LDFLAGS)' \
		-o bin/db-branch ./cmd/db-branch

test:
	go test ./...

vet:
	go vet ./...

lint:
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) run $(LINT_ARGS)

# Fails if any package under internal/ is below $(COVER_MIN)% coverage.
# internal/app is the composition root (like cmd/): `make integration` exercises it.
# pkg/ext/proto holds generated code (make proto); the packages that use it test its behavior.
# The pipe would lose the exit status of go list and go test, so it is written as
# the last line of the output and checked with the coverage figures.
cover:
	@{ pkgs=$$(go list ./internal/... ./pkg/...) && \
		go test -cover $$(printf '%s\n' "$$pkgs" | grep -v -e '/internal/app$$' -e '/pkg/ext/proto/'); \
		echo "go-test-status $$?"; } | tee /dev/stderr | awk -v min=$(COVER_MIN) ' \
		/coverage:/ { for (i = 1; i <= NF; i++) if ($$i == "coverage:") { pct = $$(i+1); sub("%", "", pct); \
			if (pct + 0 < min) { print "coverage below " min "%: " $$2 " (" pct "%)"; bad = 1 } } } \
		/^FAIL/ { bad = 1 } \
		/^go-test-status [1-9]/ { bad = 1 } \
		END { exit bad }'

# Touches a real ZFS pool (default: tank), systemd and mysqld. Run as root on a dev VM
# with the package installed (make deb && apt install ./dist/*.deb).
DB_BRANCH_TEST_POOL ?= tank
integration:
	DB_BRANCH_TEST_POOL=$(DB_BRANCH_TEST_POOL) go test -count=1 -v -tags integration ./internal/app/ ./internal/infrastructure/zfs/ ./test/integration/

# Regenerates pkg/ext/proto/**/*.pb.go. Needs protoc and, in $(GOPATH)/bin,
# protoc-gen-go (google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12) and
# protoc-gen-go-grpc (google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2).
proto:
	cd pkg/ext/proto/runtime/v1 && PATH="$$PATH:$$(go env GOPATH)/bin" protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative runtime.proto

deb: web build
	@mkdir -p dist
	GOARCH=$(GOARCH) VERSION=$(VERSION) nfpm package --packager deb --config packaging/nfpm.yaml --target dist/

# The ProxySQL module (and its dependency on the pinned ProxySQL).
deb-proxysql:
	@mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags '-s -w -X main.version=$(VERSION)' \
		-o bin/db-branch-proxysql ./cmd/db-branch-proxysql
	. packaging/proxysql/upstream.env && GOARCH=$(GOARCH) VERSION=$(VERSION) PROXYSQL_VERSION=$$PROXYSQL_VERSION \
		nfpm package --packager deb --config packaging/proxysql/nfpm.yaml --target dist/

# Every package of the free (Apache-2.0) edition built from this repository, for one architecture.
# Release builds must not inherit TAGS=dev from environment or CLI overrides.
deb-oss: override TAGS=
deb-oss: deb deb-proxysql

# A signed APT repository in dist/apt from dist/*.deb plus the mirrored
# ProxySQL release. APT_KEY is the signing key's id in gpg's keyring.
apt-repo:
	test -n "$(APT_KEY)" || { echo "set APT_KEY to the signing key id"; exit 1; }
	scripts/fetch-proxysql.sh dist/upstream
	scripts/apt-repo.sh dist/apt $(APT_KEY) dist/*.deb dist/upstream/*

clean:
	go clean -testcache
	-rm -r bin dist
