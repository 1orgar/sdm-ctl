APP_NAME := sdm-ctl
VERSION  ?= 0.8.6
DIST_DIR := dist
LDFLAGS  := -s -w -X main.version=$(VERSION)

.PHONY: all build build-arm64 build-armv7 build-amd64 test vet deb deb-armv7 deb-amd64 deb-all run-dev clean

all: test build-arm64 build-armv7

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

build-armv7:
	mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/$(APP_NAME)-linux-armv7 ./cmd/sdm-ctl

build-amd64:
	mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/$(APP_NAME)-linux-amd64 ./cmd/sdm-ctl

NFPM     ?= $(shell command -v nfpm 2>/dev/null || echo "go run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2")

deb: build-arm64
	cp $(DIST_DIR)/$(APP_NAME)-linux-arm64 $(DIST_DIR)/$(APP_NAME)-linux-pkg
	VERSION=$(VERSION) DEB_ARCH=arm64 $(NFPM) package --packager deb --target $(DIST_DIR)/$(APP_NAME)_$(VERSION)_arm64.deb
	rm -f $(DIST_DIR)/$(APP_NAME)-linux-pkg

deb-armv7: build-armv7
	cp $(DIST_DIR)/$(APP_NAME)-linux-armv7 $(DIST_DIR)/$(APP_NAME)-linux-pkg
	VERSION=$(VERSION) DEB_ARCH=armhf $(NFPM) package --packager deb --target $(DIST_DIR)/$(APP_NAME)_$(VERSION)_armhf.deb
	rm -f $(DIST_DIR)/$(APP_NAME)-linux-pkg

deb-amd64: build-amd64
	cp $(DIST_DIR)/$(APP_NAME)-linux-amd64 $(DIST_DIR)/$(APP_NAME)-linux-pkg
	VERSION=$(VERSION) DEB_ARCH=amd64 $(NFPM) package --packager deb --target $(DIST_DIR)/$(APP_NAME)_$(VERSION)_amd64.deb
	rm -f $(DIST_DIR)/$(APP_NAME)-linux-pkg

deb-all: deb deb-armv7 deb-amd64

run-dev:
	go run ./cmd/sdm-ctl --dry-run --skip-initial-rescan --listen :8080

clean:
	rm -rf $(DIST_DIR)
