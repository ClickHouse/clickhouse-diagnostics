# ClickHouse Diagnostic Tool Makefile

# Variables
BINARY_NAME=clickhouse-diagnostic
BUILD_DIR=./bin
CMD_DIR=./cmd
DIST_DIR=./dist

# Platforms to package release archives for (os/arch)
PLATFORMS=linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
# Runtime data the tool reads from the working directory. These must ship
# alongside the binary, so each release archive bundles them.
DATA_DIRS=queries.cloud queries.onprem queries.gov queries.query_analysis alerts skills cluster-collect airgap docs

# Default target
.PHONY: all
all: build

# Download dependencies
.PHONY: deps
deps:
	go mod download
	go mod tidy
	@echo "Dependencies downloaded and tidied"

# Build the application.
# Always invoke `go build` rather than guarding it with a file target whose
# prerequisites list only Go sources: the binary also carries //go:embed inputs
# (skills/clickhouse-diagnostic/, internal/dashboard/assets/) that are not .go
# files, so a prerequisite list would leave `make build` reusing a binary with a
# stale embedded skill. Go's build cache already tracks embedded files, so a
# no-op rebuild is a cache hit and costs well under a second.
.PHONY: build
build:
	@mkdir -p $(BUILD_DIR)
	go build -o $(BUILD_DIR)/$(BINARY_NAME) $(CMD_DIR)
	@echo "Built $(BINARY_NAME) successfully"

# Run the application
.PHONY: run
run: build
	$(BUILD_DIR)/$(BINARY_NAME)

# Clean build artifacts
.PHONY: clean
clean:
	rm -rf $(BUILD_DIR)
	rm -rf $(DIST_DIR)
	rm -rf clickhouse_results
	rm -rf configuration  # pre-v0.3.0 runs wrote configs here; harmless now, kept to clean old leftovers
	rm -f *.tar.gz
	@echo "Cleaned build artifacts"

# Test the application (when tests are added)
.PHONY: test
test:
	go test -v ./...

# Regenerate the security manifest (docs/security-manifest.{md,json}): an
# offline inventory of every query, table, column, path and connection the
# tool uses. TestSecurityManifestIsCurrent fails until this is re-run after a
# change to queries, alerts, flags or collectors.
.PHONY: manifest
manifest:
	go run $(CMD_DIR) manifest -out-dir docs

# Format code
.PHONY: fmt
fmt:
	go fmt ./...

# Lint code (requires golangci-lint)
.PHONY: lint
lint:
	golangci-lint run

# Create release archives for multiple platforms.
# Each archive bundles the binary with the runtime data dirs (queries.*,
# alerts) so the tool works from the extracted folder — the binary alone
# reads those files from the working directory and would otherwise fail.
# Produces .tar.gz for Unix targets and .zip for Windows, under $(DIST_DIR).
#
# CGO_ENABLED=0 keeps every artifact statically linked. Go disables cgo on its
# own when cross-compiling, so five of the six targets were already static —
# but the target matching the release runner (linux/amd64) is not a
# cross-compile, kept cgo on, and linked dynamically against the runner's
# glibc. That binary then refuses to start on an older host with
# "version `GLIBC_2.34' not found", before any of our code runs.
.PHONY: release
release: clean
	@mkdir -p $(DIST_DIR)
	@set -e; \
	for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		pkg=$(BINARY_NAME)-$$os-$$arch; \
		stage=$(DIST_DIR)/$$pkg; \
		bin=$(BINARY_NAME); \
		if [ "$$os" = "windows" ]; then bin=$(BINARY_NAME).exe; fi; \
		echo "Packaging $$pkg..."; \
		mkdir -p $$stage; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -o $$stage/$$bin $(CMD_DIR) || exit 1; \
		cp -R $(DATA_DIRS) $$stage/; \
		cp README.md AGENTS.md $$stage/ 2>/dev/null || true; \
		if [ "$$os" = "windows" ]; then \
			(cd $(DIST_DIR) && zip -qr $$pkg.zip $$pkg); \
		else \
			tar -czf $(DIST_DIR)/$$pkg.tar.gz -C $(DIST_DIR) $$pkg; \
		fi; \
		rm -rf $$stage; \
	done
	@echo "Release archives created in $(DIST_DIR)/"

# Install the binary to GOPATH/bin
.PHONY: install
install:
	go install $(CMD_DIR)

# Setup example queries
.PHONY: setup
setup:
	cp -r example-queries queries || echo "example-queries directory not found"
	@echo "Setup complete - queries directory created"

# Show help
.PHONY: help
help:
	@echo "Available commands:"
	@echo "  deps      - Download and tidy dependencies"
	@echo "  build     - Build the application"
	@echo "  manifest  - Regenerate docs/security-manifest.{md,json}"
	@echo "  run       - Build and run the application"
	@echo "  setup     - Copy example queries to queries directory"
	@echo "  clean     - Clean build artifacts and output files"
	@echo "  test      - Run tests"
	@echo "  fmt       - Format Go code"
	@echo "  lint      - Lint Go code (requires golangci-lint)"
	@echo "  release   - Create release builds for multiple platforms"
	@echo "  install   - Install binary to GOPATH/bin"
	@echo "  help      - Show this help message"

# Render three preview pages from anonymised fixtures, so panels can be
# reviewed without a live server: the Keeper incident dashboard (a Keeper
# outage on a shared-storage cluster — the Keeper Health panel and alerts),
# the alert-collapse cases (stack traces, over-cap instances, failed and
# not-applicable rules), and the schema graph from a small fixture pipeline.
# Writes bin/keeper_incident_preview.html and bin/alerts_preview.html
# (Chart.js from CDN) and bin/schema_graph_preview.html (no network at all).
.PHONY: dashboard-preview
dashboard-preview:
	mkdir -p bin
	DASHBOARD_PREVIEW_DIR=$(CURDIR)/bin go test ./internal/dashboard -run 'TestBuildHTML_(KeeperIncidentPreview|AlertsPreview)|TestBuildSchemaGraphHTML_Preview' -count=1 >/dev/null \
	  && echo "bin/keeper_incident_preview.html" && echo "bin/alerts_preview.html" \
	  && echo "bin/schema_graph_preview.html (also reachable from the preview dashboard's Schema tab)"
