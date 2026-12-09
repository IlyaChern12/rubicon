# syntax=docker/dockerfile:1.7

# Images of the Go demo services, one target each, built from the demo module
# only (context: demo/). Base images are pinned by digest; DOCKER_HUB_REGISTRY
# lets a rate-limited machine pull the same digests through a mirror.
ARG DOCKER_HUB_REGISTRY=docker.io
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

FROM ${DOCKER_HUB_REGISTRY}/library/golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    for b in inventory-redsync manual-fencing checker scenario; do \
      go build -buildvcs=false -ldflags="-s -w" -o /out/$b ./$b || exit 1; \
    done

FROM ${RUNTIME_IMAGE} AS inventory-redsync
COPY --from=build /out/inventory-redsync /usr/local/bin/inventory-redsync
EXPOSE 8080
HEALTHCHECK --interval=5s --timeout=3s --start-period=5s --retries=5 CMD ["inventory-redsync", "-healthcheck"]
ENTRYPOINT ["inventory-redsync"]

FROM ${RUNTIME_IMAGE} AS manual-fencing
COPY --from=build /out/manual-fencing /usr/local/bin/manual-fencing
EXPOSE 8080
HEALTHCHECK --interval=5s --timeout=3s --start-period=5s --retries=5 CMD ["manual-fencing", "-healthcheck"]
ENTRYPOINT ["manual-fencing"]

# checker and scenario are run on demand with docker compose run.
FROM ${RUNTIME_IMAGE} AS tools
COPY --from=build /out/checker /out/scenario /usr/local/bin/
ENTRYPOINT ["scenario"]
