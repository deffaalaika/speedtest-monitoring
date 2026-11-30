VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test run install clean

build:
	go build -ldflags "-s -w -X main.version=$(VERSION)" -o speedtest-monitoring .

test:
	go vet ./... && go test ./...

run: build
	./speedtest-monitoring

# macOS: build, install the LaunchAgent and start it
install:
	scripts/install-launchd.sh

clean:
	rm -f speedtest-monitoring
