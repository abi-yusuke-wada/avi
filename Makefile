.PHONY: build test demo

build test: export GOCACHE := $(abspath .cache/avi/go-build)
build test: export GOTMPDIR := $(abspath .cache/avi/tmp)
build test: export TMPDIR := $(abspath .cache/avi/tmp)
build test: | .cache/avi/tmp

build:
	go build -o bin/avi ./cmd/avi

test:
	go test ./cmd/... ./internal/...

.cache/avi/tmp:
	mkdir -p "$@"

demo: export AVI_DEMO_OUT := $(value OUT)
demo:
	@if [ -n "$$AVI_DEMO_OUT" ]; then \
		exec sh examples/demo.sh "$$AVI_DEMO_OUT"; \
	else \
		exec sh examples/demo.sh; \
	fi
