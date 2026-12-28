# syntax=docker/dockerfile:1

ARG CONTAINER_VERSION=1.0.2
ARG PROJECT=arcane-update
ARG SRC_REPO=https://src.erdely.in/mike/${PROJECT}
ARG SRC_REF=v${CONTAINER_VERSION}
ARG GO_VERSION=1.27

# Build on the host's native platform and cross-compile, so multi-arch
# builds (docker buildx --platform linux/amd64,linux/arm64) are fast.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG PROJECT
ARG SRC_REPO
ARG SRC_REF
ARG TARGETOS
ARG TARGETARCH

ADD ${SRC_REPO}.git#${SRC_REF} /src
WORKDIR /src

RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w" -o /out/app ./cmd/${PROJECT} \
    && mkdir -p /out/data

FROM scratch
ARG PROJECT
ARG CONTAINER_VERSION
ARG SRC_REPO
LABEL org.opencontainers.image.version=${CONTAINER_VERSION} \
      org.opencontainers.image.title=${PROJECT} \
      org.opencontainers.image.source=${SRC_REPO}

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /out/app /app
ENV ARCANE_UPDATE_LISTEN=:8080 \
    ARCANE_UPDATE_STATE_DIR=/data
VOLUME /data
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/app", "healthcheck"]
ENTRYPOINT ["/app"]
CMD ["serve"]
