GIT_HEAD = $(shell git rev-parse HEAD | head -c8)

CLOUD_BACKEND ?= https://manager.shiftytech.dev
CFG = github.com/pterodactyl/wings/config
CLOUD_FLAGS = -X $(CFG).Edition=cloud -X $(CFG).BackendURL=$(CLOUD_BACKEND)
SELF_FLAGS = -X $(CFG).Edition=selfhosted

# Two editions: "cloud" always pairs with CLOUD_BACKEND; "selfhosted" asks for a Panel
# address in Setup Mode (or `vamanager2-node setup --panel URL`).
build: build-cloud build-selfhosted

build-cloud:
	GOOS=linux GOARCH=amd64 go build -ldflags="-s -w $(CLOUD_FLAGS)" -trimpath -o build/vamanager2-node_cloud_linux_amd64 -v wings.go
	GOOS=linux GOARCH=arm64 go build -ldflags="-s -w $(CLOUD_FLAGS)" -trimpath -o build/vamanager2-node_cloud_linux_arm64 -v wings.go

build-selfhosted:
	GOOS=linux GOARCH=amd64 go build -ldflags="-s -w $(SELF_FLAGS)" -trimpath -o build/vamanager2-node_linux_amd64 -v wings.go
	GOOS=linux GOARCH=arm64 go build -ldflags="-s -w $(SELF_FLAGS)" -trimpath -o build/vamanager2-node_linux_arm64 -v wings.go

gateway:
	GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -trimpath -o build/vamanager2-gateway_linux_amd64 ./gateway/cmd/vamanager2-gateway

debug:
	go build -ldflags="-X github.com/pterodactyl/wings/system.Version=$(GIT_HEAD)" -o vamanager2-node
	sudo ./vamanager2-node --debug --ignore-certificate-errors --config config.yml --pprof --pprof-block-rate 1

# Runs a remotly debuggable session for Wings allowing an IDE to connect and target
# different breakpoints.
rmdebug:
	go build -gcflags "all=-N -l" -ldflags="-X github.com/pterodactyl/wings/system.Version=$(GIT_HEAD)" -race -o vamanager2-node
	sudo dlv --listen=:2345 --headless=true --api-version=2 --accept-multiclient exec ./vamanager2-node -- --debug --ignore-certificate-errors --config config.yml

cross-build: clean build compress

# Wings only targets Linux, so lint as Linux to cover the _linux/_unix files.
lint:
	GOOS=linux golangci-lint run ./...

clean:
	rm -rf build/vamanager2-node_*

.PHONY: all build build-cloud build-selfhosted gateway compress clean lint release
# Release assets for the node installers (dist/), as CI publishes them.
release:
	installer/build-release.sh $(GIT_HEAD) $(CLOUD_BACKEND)
