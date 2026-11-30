.PHONY: build vm test demo infra-check codex-dev

build test: export GOCACHE := $(abspath .cache/avi/go-build)
build test: export GOTMPDIR := $(abspath .cache/avi/tmp)
build test: export TMPDIR := $(abspath .cache/avi/tmp)
build test: | .cache/avi/tmp

build:
	CGO_ENABLED=0 go build -o bin/avi ./cmd/avi

vm:
	mkdir -p bin
	nix --extra-experimental-features 'nix-command flakes' build path:./nix#avi-vm --out-link bin/avi-vm-package
	ln -sfn avi-vm-package/bin/avi-vm bin/avi-vm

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

infra-check:
	tofu -chdir=infra fmt -check -recursive
	tofu -chdir=infra init -backend=false -input=false
	tofu -chdir=infra validate

codex-dev:
	codex --config 'approval_policy={granular={sandbox_approval=false, rules=false, mcp_elicitations=true, request_permissions=false, skill_approval=false}}'
