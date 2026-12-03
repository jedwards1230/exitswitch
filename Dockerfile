# syntax=docker/dockerfile:1

# --- Builder ---
# Runs natively on the build host and cross-compiles to $TARGETARCH, so a
# multi-arch build never runs the compiler under QEMU emulation. The Go minor
# version tracks the `go` directive in go.mod.
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS builder
WORKDIR /src

ARG TARGETOS
ARG TARGETARCH

# Dependency layer: rebuilt only when go.mod/go.sum change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY cmd/ cmd/
COPY internal/ internal/
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/exitswitch ./cmd/exitswitch \
    && mkdir -p /out/state

# --- Runtime ---
# Static distroless: no shell, no package manager, CA certificates included.
# It has no RUN step, so the arm64 image also builds without QEMU.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=builder /out/exitswitch /exitswitch
# Default stateFile directory, owned by the nonroot user. Without a volume the
# state lives in the container's writable layer and is lost when the container
# is recreated, and with a read-only root filesystem (as in Kubernetes) it is
# not writable at all. Mount an emptyDir (survives container restarts) or a
# PersistentVolumeClaim (survives pod deletion) here, with fsGroup 65532.
COPY --from=builder --chown=65532:65532 /out/state /var/lib/exitswitch

USER 65532:65532
# 8080: UI + JSON API (`listen`). 9090: /healthz, /readyz, /metrics (`opsListen`).
EXPOSE 8080 9090
ENTRYPOINT ["/exitswitch"]
