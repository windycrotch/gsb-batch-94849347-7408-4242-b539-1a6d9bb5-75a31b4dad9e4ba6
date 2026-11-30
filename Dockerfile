FROM golang:1.27.4-trixie@sha256:430985542100b871e108ccc00e8dcc5eef08ca14ee5825e98ebf563d8ffec4ee AS go-tools

FROM go-tools AS runtime-snapshot
ARG TARGETARCH
WORKDIR /runtime-lock
COPY packaging/runtime/prepare.go packaging/runtime/lock.json ./
RUN --mount=type=bind,source=packaging/runtime,target=/cache \
    go run prepare.go -arch "$TARGETARCH" -cache /cache -out /wolfi-runtime.tar.gz
RUN --mount=type=bind,source=packaging/runtime,target=/cache \
    sh /cache/fetch-updates.sh "$TARGETARCH" /packages

# Apply the original package-installation layer to its original Wolfi base.
# The layer contains ordinary filesystem entries and retains the APK database.
FROM cgr.dev/chainguard/wolfi-base@sha256:f451ed0bb366a673c00f8c785c525714aee443096c7e2376b7b98aa0b74c88d7 AS runtime-base
ARG VERSION=v1.1.1
ARG REVISION=unknown
LABEL org.opencontainers.image.title="Antennarr" org.opencontainers.image.version="${VERSION}" org.opencontainers.image.licenses="GPL-3.0-or-later" org.opencontainers.image.source="https://github.com/fxPPC/Antennarr" org.opencontainers.image.revision="${REVISION}"
RUN --network=none --mount=type=bind,from=runtime-snapshot,source=/wolfi-runtime.tar.gz,target=/tmp/wolfi-runtime.tar.gz \
    --mount=type=bind,from=runtime-snapshot,source=/packages,target=/packages \
    tar -xzpf /tmp/wolfi-runtime.tar.gz -C / && \
    xargs apk --no-network --no-cache --repositories-file /dev/null -X /packages add < /packages/world && \
    ffmpeg -version && ffprobe -version && setpriv --version
WORKDIR /opt/antennarr
COPY docs/licenses /usr/share/doc/antennarr/licenses
COPY LICENSE /usr/share/doc/antennarr/LICENSE
COPY packaging/entrypoint.sh /usr/local/bin/antennarr-entrypoint
RUN chmod 755 /usr/local/bin/antennarr-entrypoint
USER 0:0
EXPOSE 39192-39198
HEALTHCHECK --interval=30s --timeout=3s --start-period=30s CMD ["/usr/local/bin/antennarr", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/antennarr-entrypoint"]

FROM go-tools AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# CI tests this source revision on both architectures before release builds.
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /antennarr ./cmd/antennarr && sh packaging/source-bundle.sh /antennarr-source.tar.gz

FROM runtime-base AS runtime
COPY --from=build /antennarr /usr/local/bin/antennarr
COPY --from=build /antennarr-source.tar.gz /usr/share/doc/antennarr/source.tar.gz
