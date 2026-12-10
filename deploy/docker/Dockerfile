# syntax=docker/dockerfile:1.7

# One build stage produces all binaries; each runtime target copies its own.
# CGO stays enabled because internal/sqlinfo is planned on pg_query_go, which
# compiles libpg_query from C. The runtime base therefore needs glibc:
# distroless/base rather than distroless/static, from the same Debian release
# as the builder.

ARG GO_IMAGE=golang:1.26.11-trixie@sha256:9d04cecbc3a5e9781700b86e19d52cb120f13a4bd201f5efb35de29e4c25ba1d
ARG RUNTIME_IMAGE=gcr.io/distroless/base-debian13:nonroot@sha256:b829eafe301110cc1d4e506c54a34d3bec972934911e26c10cbd2900f85ab252

FROM ${GO_IMAGE} AS build
WORKDIR /src
ENV CGO_ENABLED=1 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
# Migrations and trigger templates are embedded through internal/fenceschema.
COPY sql ./sql
# .git is not in the build context, so the version comes from a build argument.
# Declared after go mod download to keep that layer cached across versions.
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    for bin in rubicon rubicon-control rubicon-exporter; do \
      go build -buildvcs=false \
        -ldflags="-s -w -X github.com/IlyaChern12/rubicon/internal/buildinfo.version=${VERSION}" \
        -o /out/$bin ./cmd/$bin || exit 1; \
    done

FROM ${RUNTIME_IMAGE} AS runtime
LABEL org.opencontainers.image.source="https://github.com/IlyaChern12/rubicon"
USER nonroot:nonroot

FROM runtime AS rubicon-control
COPY --from=build /out/rubicon-control /usr/local/bin/rubicon-control
EXPOSE 9091
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/rubicon-control", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/rubicon-control"]

FROM runtime AS rubicon-exporter
COPY --from=build /out/rubicon-exporter /usr/local/bin/rubicon-exporter
EXPOSE 9092
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/rubicon-exporter", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/rubicon-exporter"]

# The gateway is the last stage, so a plain `docker build` produces it.
FROM runtime AS rubicon
COPY --from=build /out/rubicon /usr/local/bin/rubicon
EXPOSE 6380 6433 9090
HEALTHCHECK --interval=5s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/rubicon", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/rubicon"]
CMD ["--config", "/etc/rubicon/rubicon.yaml"]
