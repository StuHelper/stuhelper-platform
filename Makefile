GOWORK ?= off
export GOWORK

.PHONY: setup check test build run generate check-generated hooks
setup:
	LEFTHOOK=0 pnpm install --frozen-lockfile
check: check-generated
	test -n "$(STUHELPER_PLATFORM_TEST_DSN)" || (echo "Use scripts/check-with-postgres.sh"; exit 1)
	pnpm exec stuhelper-check repository
	pnpm exec stuhelper-check standards --gates=go-pgxpool,go-sqlc,go-outbox,go-etag --require-l3-cache
	pnpm run check:docs
	node scripts/check-contracts.mjs
	node scripts/check-boundaries.mjs
	node --test scripts/*.test.mjs
	test -z "$$(find . -name '*.go' -not -path './node_modules/*' -not -name '*.gen.go' -exec gofmt -l {} +)"
	go vet ./...
	go test -race ./...
	go build ./...
	pnpm exec stuhelper-check workflows
test:
	go test -race ./...
build:
	go build ./...
run:
	go run ./examples/server
generate:
	node scripts/generate.mjs
check-generated:
	node scripts/generate.mjs --check
hooks:
	pnpm exec lefthook install
