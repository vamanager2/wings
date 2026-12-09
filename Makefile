GIT_HEAD = $(shell git rev-parse HEAD | head -c8)

build:
	GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -gcflags "all=-trimpath=$(pwd)" -o build/vamanager2-node_linux_amd64 -v wings.go
	GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -gcflags "all=-trimpath=$(pwd)" -o build/vamanager2-node_linux_arm64 -v wings.go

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

.PHONY: all build compress clean lint