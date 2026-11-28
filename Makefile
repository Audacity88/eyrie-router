BINARY_NAME := eyrie
BUILD_DIR := bin
VERSION := 0.2.1
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -ldflags "-X github.com/Audacity88/eyrie-router/internal/config.Version=$(VERSION) -X github.com/Audacity88/eyrie-router/internal/config.Commit=$(COMMIT)"
GOBIN := $(shell go env GOPATH)/bin

# Disable built-in Modula-2 rules that try to compile go.mod with m2c
%: %.mod
%.o: %.mod

.PHONY: build dev dev-go dev-web clean test lint web install uninstall ensure-air

build: web embed
	go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/eyrie

# Install air (Go live-reload) if missing
ensure-air:
	@command -v air >/dev/null 2>&1 || test -x $(GOBIN)/air || \
		(echo "Installing air..."; go install github.com/air-verse/air@latest)

# Resolve air binary at recipe time (not parse time) so ensure-air can
# install it first. Using $(shell ...) at the top level would capture an
# empty value before air is installed, breaking `make dev` / `make dev-go`
# on fresh systems.
AIR = $$(test -x $(GOBIN)/air && echo $(GOBIN)/air || command -v air 2>/dev/null)

# Run both Go (air) and Vite dev servers. Ctrl-C stops both.
dev: ensure-air dev-static
	@trap 'kill 0' EXIT; \
	$(AIR) & \
	echo "Waiting for backend to be ready..."; \
	until curl -sS --max-time 2 http://127.0.0.1:7200/api/picker/catalog 2>/dev/null | head -c 1 | grep -q '{'; do sleep 0.5; done; \
	echo "Backend ready (API answered JSON), starting Vite..."; \
	cd web && npm run dev & \
	wait

# Run only the Go backend with auto-reload
dev-go: ensure-air dev-static
	@$(AIR)

# Run only the Vite frontend dev server
dev-web:
	cd web && npm run dev

# Ensure static dir has a placeholder so //go:embed compiles in dev mode
dev-static:
	@mkdir -p internal/server/static
	@test -f internal/server/static/index.html || \
		echo '<!doctype html><html><body>Use Vite dev server</body></html>' > internal/server/static/index.html

web:
	@if [ -d web/node_modules ]; then \
		node_ok() { \
			version=$$("$$@" -v 2>/dev/null) || return 1; \
			major=$${version#v}; major=$${major%%.*}; \
			case "$$major" in ''|*[!0-9]*) return 1 ;; esac; \
			[ "$$major" -ge 22 ]; \
		}; \
		if ! node_ok node; then \
			found=$${version:-not installed}; selected=; \
			for node_bin in "$$HOME"/.nvm/versions/node/v*/bin; do \
				if node_ok "$$node_bin/node"; then \
					PATH="$$node_bin:$$PATH"; export PATH; selected=1; break; \
				fi; \
			done; \
			if [ -z "$$selected" ]; then \
				echo "Eyrie's web build needs Node 22 or newer; found $$found" >&2; \
				exit 1; \
			fi; \
		fi; \
		cd web && npm run build; \
	else \
		echo "Skipping web build (run 'cd web && npm install' first)"; \
		mkdir -p web/dist && echo '<!doctype html><html><body>Dashboard not built</body></html>' > web/dist/index.html; \
	fi

embed: web
	rm -rf internal/server/static
	mkdir -p internal/server/static
	cp -r web/dist/* internal/server/static/

clean:
	rm -rf $(BUILD_DIR) web/dist

test:
	go test ./...

lint:
	go vet ./...

install: build
	mkdir -p $(HOME)/.local/bin
	cp $(BUILD_DIR)/$(BINARY_NAME) $(HOME)/.local/bin/$(BINARY_NAME)
	@mkdir -p $(HOME)/.eyrie
	@test -f $(HOME)/.eyrie/registry.json || \
		(cp registry.json $(HOME)/.eyrie/registry.json && echo "Seeded ~/.eyrie/registry.json")
	@test -f $(HOME)/.eyrie/personas.json || \
		(cp personas.json $(HOME)/.eyrie/personas.json && echo "Seeded ~/.eyrie/personas.json")

uninstall:
	rm -f $(HOME)/.local/bin/$(BINARY_NAME)
