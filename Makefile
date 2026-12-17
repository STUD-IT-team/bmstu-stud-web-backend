.DEFAULT_GOAL := build
GO ?= go
.PHONY: download build test race vet lint vuln
download:
	$(GO) mod download
	$(GO) mod verify
build:
	CGO_ENABLED=0 $(GO) build -trimpath -buildvcs=false -o bin/app ./cmd/app
test:
	$(GO) test ./...
race:
	$(GO) test -race ./...
vet:
	$(GO) vet ./...
lint:
	golangci-lint run
vuln:
	govulncheck ./...
