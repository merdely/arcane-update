# syntax=docker/dockerfile:1
# arcane-update: the web UI by default ("serve"); the CLI works too, e.g.
#   docker run --rm -it -e ARCANE_URL=… -e ARCANE_API_KEY=… arcane-update -n
ARG GO_IMAGE=golang:1.27-alpine
ARG BASE_IMAGE=gcr.io/distroless/static-debian13:nonroot

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/arcane-update ./cmd/arcane-update \
 && mkdir -p /out/data

FROM ${BASE_IMAGE}
COPY --from=build /out/arcane-update /arcane-update
COPY --from=build --chown=65532:65532 /out/data /data
ENV ARCANE_UPDATE_LISTEN=:8080 \
    ARCANE_UPDATE_STATE_DIR=/data
VOLUME /data
EXPOSE 8080
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/arcane-update", "healthcheck"]
ENTRYPOINT ["/arcane-update"]
CMD ["serve"]
