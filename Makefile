GO ?= go
VERSION ?= $(shell git describe --always --dirty 2>/dev/null || echo dev)

.PHONY: build check test test-fork smoke-alpaca smoke-rpc

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/poppie ./cmd/poppie
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/monitor ./cmd/monitor

# What CI runs.
check:
	test -z "$$(gofmt -l .)"
	$(GO) vet ./...
	$(GO) run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...
	$(GO) run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
	$(GO) test -race -count=1 ./...

test:
	$(GO) test -race ./...

# Fork scenarios need anvil, forge and an Arbitrum archive RPC: ARB_RPC_URL,
# or ALCHEMY_API_KEY in .env.
test-fork:
	@set -a; [ -f .env ] && . ./.env; set +a; \
	ARB_RPC_URL="$${ARB_RPC_URL:-https://arb-mainnet.g.alchemy.com/v2/$$(printf %s "$$ALCHEMY_API_KEY" | tr -d '\r')}" \
	$(GO) test -count=1 -timeout 40m -v ./test/arbfork/

# Live Alpaca IEX snapshots for every profile ticker (not in CI): ALPACA_KEY, ALPACA_SECRET in .env.
smoke-alpaca:
	@set -a; [ -f .env ] && . ./.env; set +a; \
	ALPACA_KEY="$$(printf %s "$$ALPACA_KEY" | tr -d '\r')" ALPACA_SECRET="$$(printf %s "$$ALPACA_SECRET" | tr -d '\r')" \
	$(GO) test -count=1 -v -run TestAlpacaLive ./internal/quotes/

# Live read quorum over free Arbitrum endpoints (not in CI): per-endpoint pinned reads and getLogs
# ranges, then one cycle's reads by quorum. POPPIE_SMOKE_RPC_URLS overrides the list; Alchemy is
# added when ALCHEMY_API_KEY is in .env.
smoke-rpc:
	@set -a; [ -f .env ] && . ./.env; set +a; \
	k="$$(printf %s "$$ALCHEMY_API_KEY" | tr -d '\r')"; \
	POPPIE_SMOKE_RPC_URLS="$${POPPIE_SMOKE_RPC_URLS:-https://arb1.arbitrum.io/rpc,https://arbitrum-one-rpc.publicnode.com,https://arbitrum.drpc.org$${k:+,https://arb-mainnet.g.alchemy.com/v2/$$k}}" \
	$(GO) test -count=1 -v -run TestRPCQuorumLive ./internal/chain/
