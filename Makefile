GO        ?= go
REGION    ?= us-central1
PROJECT   ?= $(POPPIE_GCP_PROJECT)
IMAGE     ?= $(REGION)-docker.pkg.dev/$(PROJECT)/poppie/poppie-server

.PHONY: build test vet lint clean docker deploy-push deploy-monitor

build:
	$(GO) build -o bin/push ./cmd/push
	$(GO) build -o bin/push-local ./cmd/push-local
	$(GO) build -o bin/monitor ./cmd/monitor
	$(GO) build -o bin/monitor-local ./cmd/monitor-local
	$(GO) build -o bin/server ./cmd/server
	$(GO) build -o bin/alert-relay ./cmd/alert-relay

test:
	$(GO) test ./...

test-unit:
	$(GO) test -short ./...

vet:
	$(GO) vet ./...

clean:
	rm -rf bin

docker:
	docker build -t $(IMAGE):latest .

# Each chain is a separate Cloud Run service with its own scheduler job.
# concurrency=1 + max-instances=1 prevents overlapping runs.
deploy-push: docker
	gcloud run deploy poppie-push-$(CHAIN) \
		--image=$(IMAGE):latest --region=$(REGION) --project=$(PROJECT) \
		--no-allow-unauthenticated --concurrency=1 --max-instances=1 \
		--memory=256Mi --cpu=1 --timeout=120s \
		--set-env-vars=POPPIE_ROLE=push,POPPIE_CHAIN=$(CHAIN),POPPIE_GCP_PROJECT=$(PROJECT),POPPIE_KMS_KEY_NAME=$(KMS_KEY)

deploy-monitor: docker
	gcloud run deploy poppie-monitor-$(CHAIN) \
		--image=$(IMAGE):latest --region=$(REGION) --project=$(PROJECT) \
		--no-allow-unauthenticated --concurrency=1 --max-instances=1 \
		--memory=256Mi --cpu=1 --timeout=60s \
		--set-env-vars=POPPIE_ROLE=monitor,POPPIE_CHAIN=$(CHAIN),POPPIE_GCP_PROJECT=$(PROJECT)

# v2 (Arbitrum) work. test/integration (BSC anvil suite) is excluded: it
# fails on the base commit (its oracle fixture is the old int256 contract
# and the harness drives Pyth), unrelated to v2. See V2.md and poppieOracle docs/evaluation/Keeper.md (KEEP-2).
V2_PKGS = $(shell $(GO) list ./... | grep -v /test/integration)

test-v2:
	$(GO) test $(V2_PKGS)

# Fork scenarios need ARB_RPC_URL, anvil and forge.
test-arbfork:
	$(GO) test -count=1 -v ./test/arbfork/

kms-emu:
	$(GO) build -o bin/kms-emu ./cmd/kms-emu
