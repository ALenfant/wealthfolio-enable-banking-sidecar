# syntax=docker/dockerfile:1
# Static, CGO-free build on a distroless non-root base (DESIGN.md §2, §13).
# Base images are pinned by digest; Renovate/Dependabot can bump them.

FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=""
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo.Version=${VERSION} -X github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo.Commit=${COMMIT}" \
      -o /out/wfeb ./cmd/wfeb && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG VERSION=dev
LABEL org.opencontainers.image.title="wealthfolio-enable-banking-sidecar" \
      org.opencontainers.image.description="Sync bank transactions from Enable Banking into Wealthfolio" \
      org.opencontainers.image.source="https://github.com/ALenfant/wealthfolio-enable-banking-sidecar" \
      org.opencontainers.image.licenses="AGPL-3.0-only" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/wfeb /usr/local/bin/wfeb
# Empty, non-root-owned data directory: named volumes inherit its ownership.
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
VOLUME ["/data"]
EXPOSE 8080
ENV WFEB_DATA_DIR=/data \
    WFEB_LISTEN=:8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/wfeb", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/wfeb"]
CMD ["serve"]
