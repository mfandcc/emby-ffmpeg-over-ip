VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG     := github.com/mfandcc/emby-ffmpeg-over-ip/pkg/version
LDFLAGS := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).BuildDate=$(DATE)

.PHONY: test vet build build-linux-amd64 build-linux-arm64 clean

vet:
	go vet ./...

test: vet
	go test -v -race -cover ./...

build:
	mkdir -p dist
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/emby-ffmpeg-over-ip-server ./cmd/server
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/emby-ffmpeg-over-ip-client ./cmd/client

build-linux-amd64:
	mkdir -p dist
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/emby-ffmpeg-over-ip-server-linux-amd64 ./cmd/server
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/emby-ffmpeg-over-ip-client-linux-amd64 ./cmd/client

build-linux-arm64:
	mkdir -p dist
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/emby-ffmpeg-over-ip-server-linux-arm64 ./cmd/server
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/emby-ffmpeg-over-ip-client-linux-arm64 ./cmd/client

clean:
	rm -rf dist coverage.out
