# syntax=docker/dockerfile:1

# Base images are pinned by digest on purpose (hard requirement: pinned image
# digests, non-root containers). Refresh them deliberately — bump the tag,
# pull, verify, update the digest.
#
# digests verified 2026-12-10 via docker pull + docker images --digests.

ARG GO_IMAGE=golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
# Embed matching agent binaries so the containerized server serves /dl.
RUN CGO_ENABLED=0 go run ./cmd/gen-dist
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X openrelay/internal/version.Version=${VERSION}" \
      -o /out/openrelay-server ./cmd/server && \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X openrelay/internal/version.Version=${VERSION}" \
      -o /out/openrelay-agent ./cmd/agent

# Distroless cannot create directories at runtime, and a fresh named volume
# is root-owned unless the image provides the mountpoint with correct
# ownership. The .keep file makes COPY materialize /home/nonroot/data as
# uid 65532 so Docker initializes the volume as writable by nonroot.
#
# NOTE: distroless nonroot is uid/gid 65532 — not 65534 (nobody). Ownership
# everywhere below must match the USER the final stage runs as.
RUN mkdir -p /out/data \
    && printf "openrelay data volume\n" > /out/data/.keep \
    && chown -R 65532:65532 /out/data

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/openrelay-server /usr/local/bin/openrelay-server
COPY --from=build /out/openrelay-agent /usr/local/bin/openrelay-agent
COPY --from=build --chown=65532:65532 /out/data /home/nonroot/data
USER 65532:65532
WORKDIR /home/nonroot
ENV OR_DATA_DIR=/home/nonroot/data
VOLUME /home/nonroot/data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/openrelay-server"]
