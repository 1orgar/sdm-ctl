APP_NAME := sdm-ctl
VERSION  ?= 0.8.1
DIST_DIR := dist
LDFLAGS  := -s -w -X main.version=$(VERSION)

.PHONY: all build build-arm64 test vet deb run-dev clean

all: test build-arm64

test:
	go test -v ./...

vet:
	go vet ./...

build:
	mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/$(APP_NAME) ./cmd/sdm-ctl

build-arm64:
	mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/$(APP_NAME)-linux-arm64 ./cmd/sdm-ctl

NFPM     ?= $(shell command -v nfpm 2>/dev/null || echo "go run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2")

deb: build-arm64
	VERSION=$(VERSION) $(NFPM) package --packager deb --target $(DIST_DIR)/$(APP_NAME)_$(VERSION)_arm64.deb

run-dev:
	go run ./cmd/sdm-ctl --dry-run --skip-initial-rescan --listen :8080

clean:
	rm -rf $(DIST_DIR)
