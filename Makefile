.PHONY: help lint lint-strict vulncheck docs test test-e2e test-claude check format build install clean dist cover

VERSION ?= dev
export VULNCHECK_DB ?= https://vuln.go.dev
LDFLAGS      := -X main.version=$(VERSION)
LDFLAGS_DIST := -s -w -X main.version=$(VERSION)

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-12s %s\n", $$1, $$2}'

lint: ## Lint (go vet + staticcheck)
	go vet ./...
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

lint-strict: ## Lint (golangci-lint: errcheck, gosec, revive, gofumpt, ...)
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run ./...

vulncheck: ## Scan imports + call graph for known Go vulnerabilities
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 -db "$$VULNCHECK_DB" ./...

docs: ## Lint markdown
	npx --yes markdownlint-cli2 "**/*.md" "#node_modules"

test: ## Run tests with race detection
	go test -race -count=1 ./...

test-e2e: build ## Run E2E tests (requires built binary)
	go test -race -count=1 -tags=e2e ./internal/e2e/...

test-claude: ## Run the real Claude Code against the real binary (needs claude and tmux; slow)
	go test -tags claude -count=1 -v -timeout 10m ./internal/claudeaccept/

check: lint lint-strict vulncheck docs test ## Run all quality gates

format: ## Format code
	gofmt -w .

build: ## Build binary
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o mcp-proxy ./cmd/mcp-proxy

install: build ## Install binary to ~/.local/bin
	install -d ~/.local/bin
	install -m 0755 mcp-proxy ~/.local/bin/mcp-proxy

clean: ## Remove build artifacts
	rm -f mcp-proxy coverage.out
	rm -rf dist/

dist: clean ## Cross-compile for all platforms
	mkdir -p dist
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -ldflags="$(LDFLAGS_DIST)" -o dist/mcp-proxy-darwin-arm64 ./cmd/mcp-proxy
	CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64 go build -ldflags="$(LDFLAGS_DIST)" -o dist/mcp-proxy-darwin-amd64 ./cmd/mcp-proxy
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -ldflags="$(LDFLAGS_DIST)" -o dist/mcp-proxy-linux-arm64  ./cmd/mcp-proxy
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -ldflags="$(LDFLAGS_DIST)" -o dist/mcp-proxy-linux-amd64  ./cmd/mcp-proxy

cover: ## Test with coverage report
	go test -cover -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out
