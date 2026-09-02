.PHONY: generate test unit build verify e2e packaging-acceptance gate-e bench bench-smoke

generate:
	go run ./deploy/generate -output deploy/manifest/local-rwx.yaml

unit:
	go test ./...

test: unit

build:
	mkdir -p .tmp
	go build -o .tmp/local-rwx-controller ./cmd/controller

verify: generate
	git diff --check
	git diff --exit-code -- deploy/manifest/local-rwx.yaml
	git diff --exit-code -- deploy/kustomize/base/install.yaml
	go test ./...
	go vet ./...
	$(MAKE) build

e2e:
	./test/e2e/run.sh

packaging-acceptance:
	@for scenario in manifest helm kustomize upgrade; do \
		./test/packaging/acceptance.sh "$$scenario" || exit; \
	done

# Fails closed until benchmark evidence measured on real multi-node hardware is
# committed. The tag release workflow runs this before anything is built.
gate-e:
	./hack/gate-e-guard.sh

# Gate E evidence. Publishes only when the cluster hardware can support the
# claim the numbers would make; see test/bench/README.md.
bench:
	./test/bench/run.sh

bench-smoke:
	./test/bench/run.sh --smoke
