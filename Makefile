.PHONY: build test test-race vet lint verify agent-install agent-test web-deps web-install web-build web-test api-lint docker-test docker-images dev

build: web-build
	CGO_ENABLED=0 go build ./cmd/pandbox
	CGO_ENABLED=0 go build ./cmd/pandbox-tool-worker

test:
	CGO_ENABLED=0 go test ./...
	$(MAKE) web-test

# The public Go check runs the race tests on one P. In Go 1.26 all timers of
# a testing/synctest bubble share one race context, so two of them firing on
# two threads can crash the race runtime (SIGSEGV, or "ThreadSanitizer: CHECK
# failed"): golang/go#76691, fixed in Go 1.27. -cpu=1 runs each test on one P
# while packages still build and test in parallel. Drop it with the move to
# Go 1.27.
test-race:
	CGO_ENABLED=1 go test -race -cpu=1 -count=1 ./...

vet:
	go vet ./...

lint: vet api-lint

verify: test test-race lint agent-test build

agent-install:
	cd runtime-agent && npm ci --no-audit --no-fund
	cd runtime-agent && ./build-patched-xterm.sh agent

agent-test: agent-install
	cd runtime-agent && npm test

web-deps:
	cd web && npm ci --no-audit --no-fund

web-install: web-deps
	cd runtime-agent && ./build-patched-xterm.sh web

web-build: web-install
	cd web && npm run build

web-test: web-install
	cd web && npm test

api-lint: web-deps
	web/node_modules/.bin/redocly lint api/openapi.yaml

# Requires an isolated Linux Docker engine with cgroup v2. CI supplies immutable
# test image variables and runs this target-equivalent suite as a mandatory job.
docker-test:
	test -n "$$PANDBOX_TEST_SANDBOX_IMAGE"
	go test -v -tags=dockerintegration -count=1 ./internal/runtime/docker

docker-images:
	arch="$$(docker info --format '{{.Architecture}}')"; \
	case "$$arch" in amd64|x86_64) platform=linux/amd64 ;; arm64|aarch64) platform=linux/arm64 ;; *) echo "unsupported Docker architecture: $$arch" >&2; exit 2 ;; esac; \
	PANDBOX_BUILD_PLATFORM="$$platform" \
	PANDBOX_BUILD_REVISION="$$(git rev-parse HEAD)" \
	PANDBOX_BUILD_SOURCE="$${PANDBOX_BUILD_SOURCE:-unknown}" \
	SOURCE_DATE_EPOCH="$$(git show -s --format=%ct HEAD)" \
		deploy/build-local-images.sh "$$PWD"

dev:
	test -n "$(CONFIG)"
	@if [ "$$(uname -s)" = Darwin ]; then \
		deploy/install.sh --config-file "$(CONFIG)"; \
	else sudo --preserve-env=DOCKER_CONTEXT deploy/install.sh --config-file "$(CONFIG)"; fi
