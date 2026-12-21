VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/pgtool ./cmd/pgtool

release:
	@for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do \
		os=$${t%/*}; arch=$${t#*/}; ext=$$( [ $$os = windows ] && echo .exe ); \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pgtool-$$os-$$arch$$ext ./cmd/pgtool; \
	done

# Needs two throwaway databases: make test PGTOOL_TEST_A=postgres://... PGTOOL_TEST_B=postgres://...
test:
	go vet ./... && go test -race ./...

.PHONY: build release test
