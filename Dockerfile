FROM --platform=$BUILDPLATFORM node:24.20.0-bookworm@sha256:be23f54a88d34e8824c741b19b91064094f92c1c97b194144bfc8b50d67258e2 AS web-builder

WORKDIR /src

# Enable corepack to use pnpm version from package.json packageManager field
RUN corepack enable

# Copy dependency manifests before application sources so source-only changes
# can reuse the dependency layer.
COPY .browserslistrc package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY packages/web/package.json packages/web/
COPY patches/ patches/

# Install dependencies
RUN pnpm install --frozen-lockfile --filter hami-webui-web...

COPY packages/web/ packages/web/
COPY brand/svg/ brand/svg/
COPY scripts/precompress-web-assets.mjs scripts/precompress-web-assets.mjs

# Build the browser application. Node.js is a build-time dependency only; the
# production image runs the Go Web entry below.
RUN pnpm --filter hami-webui-web run build

# Pre-compress immutable browser assets once at build time. The Web entry serves
# these siblings when the client advertises gzip support.
RUN pnpm run precompress:web-assets

FROM --platform=$BUILDPLATFORM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS go-base

WORKDIR /src/server

FROM go-base AS unified-builder

ARG BUILDARCH
ARG DEBIAN_SNAPSHOT=20260824T000000Z
ARG UNZIP_VERSION=6.0-28

# Match the pinned Go toolchain across unified and CI build paths.
RUN sed -i -E \
      -e "s|https?://deb.debian.org/debian-security|https://snapshot.debian.org/archive/debian-security/${DEBIAN_SNAPSHOT}|g" \
      -e "s|https?://deb.debian.org/debian|https://snapshot.debian.org/archive/debian/${DEBIAN_SNAPSHOT}|g" \
    /etc/apt/sources.list.d/debian.sources && \
    apt-get -o Acquire::Check-Valid-Until=false update && \
    apt-get install -y --no-install-recommends "unzip=${UNZIP_VERSION}" && \
    test -s /etc/ssl/certs/ca-certificates.crt && \
    rm -rf /var/lib/apt/lists/*

COPY server/hack/install-protoc.sh /tmp/install-protoc.sh
RUN bash /tmp/install-protoc.sh /usr/local "${BUILDARCH}" && \
    rm /tmp/install-protoc.sh

COPY server/Makefile ./
RUN make install-deps

COPY server/go.mod server/go.sum ./
RUN go mod download

COPY server/ ./
RUN make generate verify-mod

ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=
RUN --mount=type=cache,target=/root/.cache/go-build \
    make build-linux TARGET_ARCH=${TARGETARCH} DIRS=hami-webui VERSION="${VERSION}" COMMIT="${COMMIT}"

FROM scratch AS unified

WORKDIR /apps

COPY --from=unified-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=unified-builder /usr/share/zoneinfo/ /usr/share/zoneinfo/
COPY --from=unified-builder --chown=65532:65532 /src/server/build/hami-webui /apps/hami-webui
COPY --from=web-builder --chown=65532:65532 /src/public/ /apps/public/

USER 65532:65532

EXPOSE 3000 8000

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/apps/hami-webui", "--healthcheck"]

ENTRYPOINT ["/apps/hami-webui"]
CMD ["--conf", "/apps/config/config.yaml"]
