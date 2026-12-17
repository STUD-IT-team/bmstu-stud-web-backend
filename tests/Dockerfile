# syntax=docker/dockerfile:1
FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS checks
ENV GOMAXPROCS=2 GOMEMLIMIT=640MiB
WORKDIR /src
COPY Makefile go.mod go.sum ./
RUN make download
COPY cmd/app/ cmd/app/
COPY internal/ internal/
COPY docs/openapi.json docs/openapi.json
COPY .golangci.yml ./
RUN go mod tidy -diff && test -z "$(gofmt -l cmd internal)" && make build && go version -m bin/app
CMD ["make","vet","test","race"]

FROM checks AS audit
RUN --mount=type=cache,target=/root/.cache/go-build \
    go install golang.org/x/vuln/cmd/govulncheck@v1.11.0 && \
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
CMD ["sh","-ec","make lint vuln && govulncheck -mode=binary bin/app"]
