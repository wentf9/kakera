# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

WORKDIR /src

# Copy tools/kakeravet/go.mod only so go.work parses; its deps are unused by the prod binary.
COPY go.work go.mod go.sum ./
COPY core/go.mod core/go.sum ./core/
COPY tools/kakeravet/go.mod tools/kakeravet/go.sum ./tools/kakeravet/
RUN GOWORK=off go mod download \
 && (cd core && GOWORK=off go mod download)

COPY cmd ./cmd
COPY core ./core
COPY internal ./internal

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG TARGETVARIANT=""
ARG VERSION=v0.1.0
ARG COMMIT=unknown
ARG DATE=unknown

RUN set -eu; \
    if [ "${TARGETARCH}" = "arm" ] && [ -n "${TARGETVARIANT}" ]; then \
        export GOARM="${TARGETVARIANT#v}"; \
    fi; \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build \
        -trimpath \
        -ldflags "-s -w -X 'main.buildVersion=${VERSION}' -X 'main.buildCommit=${COMMIT}' -X 'main.buildTime=${DATE}'" \
        -o /out/kakera \
        ./cmd/kakera; \
    mkdir -p /out/rootfs/downloads /out/rootfs/state; \
    chown 65532:65532 /out/rootfs/downloads /out/rootfs/state; \
    chmod 0755 /out/rootfs/downloads; \
    chmod 0700 /out/rootfs/state

FROM gcr.io/distroless/static-debian12:nonroot

LABEL org.opencontainers.image.title="Kakera" \
      org.opencontainers.image.description="Pure-Go high-concurrency download engine with native API v1, built-in WebUI, and optional Aria2/qBittorrent/Transmission compat adapters" \
      org.opencontainers.image.source="https://github.com/wentf9/kakera"

COPY --from=builder /out/kakera /kakera
COPY --from=builder --chown=65532:65532 /out/rootfs /

USER 65532:65532
EXPOSE 6800/tcp 26881/tcp 26881/udp
VOLUME ["/downloads", "/state"]

ENTRYPOINT ["/kakera"]
CMD ["serve", "--listen-addr", "0.0.0.0", "--dir", "/downloads", "--state-dir", "/state"]
