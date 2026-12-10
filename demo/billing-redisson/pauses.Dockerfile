# syntax=docker/dockerfile:1.7

# pauses-tap for the Redisson service (context: demo/). The JVM cannot load
# the Go tap in-process, so in the observability profile an init container
# from this image copies the binary into a shared volume, and the unchanged
# billing-redisson image runs the JVM under it (deploy/observability).
ARG DOCKER_HUB_REGISTRY=docker.io
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

FROM ${DOCKER_HUB_REGISTRY}/library/golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -buildvcs=false -ldflags="-s -w" -o /out/pauses-tap ./internal/pauses/cmd/pauses-tap

FROM ${RUNTIME_IMAGE}
COPY --from=build /out/pauses-tap /usr/local/bin/pauses-tap
ENTRYPOINT ["pauses-tap"]
CMD ["-install", "/pauses"]
