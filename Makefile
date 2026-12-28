SHELL := /bin/bash
GO ?= go

.PHONY: setup run stop down logs check test-local test race vet security sbom reconcile verify-chain rpc-smoke backup restore-test harden-roles test-postgres test-audit test-recovery test-soak test-operator-backup test-browser

setup:
	@test -n "$(RECEIVER)" || (echo 'Usage: make setup RECEIVER=0x...' >&2; exit 2)
	@./scripts/setup-env.sh "$(RECEIVER)"

run:
	@test -f .env || (echo 'Missing .env; run make setup RECEIVER=0x...' >&2; exit 1)
	docker compose up --build -d

stop:
	docker compose stop

down:
	docker compose down --remove-orphans

logs:
	docker compose logs -f --tail=200 ledger

test:
	GOTOOLCHAIN=go1.27.5 $(GO) test ./...

race:
	GOTOOLCHAIN=go1.27.5 $(GO) test -race ./...

vet:
	GOTOOLCHAIN=go1.27.5 $(GO) vet ./...

.PHONY: verify
verify: check

check: test-local
	./scripts/security.sh

test-local:
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)
	GOTOOLCHAIN=go1.27.5 $(GO) mod verify
	GOTOOLCHAIN=go1.27.5 $(GO) vet ./...
	GOTOOLCHAIN=go1.27.5 $(GO) test ./...
	GOTOOLCHAIN=go1.27.5 $(GO) test -race ./...
	GOTOOLCHAIN=go1.27.5 $(GO) test ./internal/domain -run '^$$' -fuzz '^FuzzWeiRoundTrip$$' -fuzztime=5s
	./scripts/test-postgres.sh
	./scripts/test-postgres.sh audit
	./scripts/test-postgres.sh recovery
	bash ./scripts/test-operator-backup.sh

security:
	./scripts/security.sh

sbom:
	./scripts/install-security-tools.sh
	GOTOOLCHAIN=go1.27.5 ./.tools/bin/cyclonedx-gomod mod -json -output sbom.json

reconcile:
	docker compose run --rm reconcile

verify-chain:
	docker compose exec -T ledger /app/ledgerctl verify-chain

rpc-smoke:
	docker compose exec -T ledger /app/ledgerctl rpc-smoke

backup:
	./scripts/backup.sh

restore-test:
	@test -n "$(BACKUP)" || (echo 'Usage: make restore-test BACKUP=backups/file.dump' >&2; exit 2)
	./scripts/restore-test.sh "$(BACKUP)"

harden-roles:
	./scripts/harden-roles.sh

test-postgres:
	./scripts/test-postgres.sh

test-audit:
	./scripts/test-postgres.sh audit

test-recovery:
	./scripts/test-postgres.sh recovery

# Optional sustained fixture run; duration may be overridden (60–1800 s).
test-soak:
	LEDGER_AUDIT_SOAK_SECONDS="$${LEDGER_AUDIT_SOAK_SECONDS:-180}" ./scripts/test-postgres.sh audit

test-operator-backup:
	bash ./scripts/test-operator-backup.sh

# Live RPC and local browser; intentionally separate from deterministic check.
test-browser:
	bash ./scripts/test-browser.sh
