.PHONY: generate test unit build verify e2e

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
	go test ./...
	go vet ./...
	$(MAKE) build

e2e:
	./test/e2e/run.sh
