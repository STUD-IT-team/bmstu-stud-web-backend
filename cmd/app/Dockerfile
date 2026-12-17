# syntax=docker/dockerfile:1
ARG GO_IMAGE=golang:1.26.12-bookworm
ARG RUNTIME_IMAGE=debian:bookworm-slim
FROM ${GO_IMAGE} AS builder
WORKDIR /src
COPY Makefile go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod make download
COPY cmd/app/ cmd/app/
COPY internal/ internal/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build make build

FROM ${GO_IMAGE} AS goose
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go install -tags='no_clickhouse no_mssql no_mysql no_sqlite3 no_vertica no_ydb no_libsql no_turso' github.com/pressly/goose/v3/cmd/goose@v3.26.0

FROM ${RUNTIME_IMAGE} AS migrator
COPY --from=goose /go/bin/goose /usr/local/bin/goose
COPY migrations/*.sql /migrations/
COPY --chmod=0555 deployment/ops/migrate /usr/local/bin/migrate
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/migrate"]
CMD ["status"]

FROM ${RUNTIME_IMAGE} AS runtime
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /usr/share/zoneinfo/ /usr/share/zoneinfo/
COPY --from=builder /src/bin/app /usr/local/bin/app
USER 10001:10001
EXPOSE 5000
ENTRYPOINT ["/usr/local/bin/app"]
