VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
PREFIX  ?= $(HOME)/.local
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build install test vet clean

build:
	go build -ldflags '$(LDFLAGS)' -o bin/vmpal-orb .

install:
	mkdir -p $(PREFIX)/bin
	go build -ldflags '$(LDFLAGS)' -o $(PREFIX)/bin/vmpal-orb .

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf bin
