# syntax=docker/dockerfile:1.7
# WrongEndpoint: one static binary that serves the API, the web application and the
# delivery worker. Build arguments pin the toolchain images.
ARG GO_IMAGE=golang:1.26.11-bookworm
ARG NODE_IMAGE=node:26.13.0-bookworm-slim
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

# The web and Go stages run on the build platform and cross-compile, so a multi-platform
# build (linux/amd64 and linux/arm64) needs no emulation. The web bundle is the same for
# every platform; Go builds for TARGETOS and TARGETARCH.

# ---- web application
FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS web
WORKDIR /src
RUN npm install -g pnpm@11.1.2
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY sdk/typescript/package.json sdk/typescript/
COPY web/package.json web/
COPY e2e/package.json e2e/
RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm install --frozen-lockfile --filter @wrongendpoint/web... --filter @wrongendpoint/sdk
COPY api/ api/
COPY sdk/typescript/ sdk/typescript/
COPY web/ web/
RUN mkdir -p internal/web/dist && pnpm --filter @wrongendpoint/web build

# ---- Go binaries
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath GOOS=${TARGETOS} GOARCH=${TARGETARCH}
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
COPY --from=web /src/internal/web/dist/ internal/web/dist/
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -ldflags "-s -w -X github.com/apet97/wrongendpoint/internal/config.Version=${VERSION}" -o /out/wrongendpoint-server ./cmd/wrongendpoint-server && \
    go build -ldflags "-s -w -X github.com/apet97/wrongendpoint/internal/config.Version=${VERSION}" -o /out/wrongendpoint ./cmd/wrongendpoint

# ---- optional managed Git runtime
FROM debian:trixie-slim AS runtime-git
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/wrongendpoint-server /usr/local/bin/wrongendpoint-server
COPY --from=build /out/wrongendpoint /usr/local/bin/wrongendpoint
COPY LICENSE NOTICE THIRD_PARTY_NOTICES.md /usr/share/doc/wrongendpoint/
COPY --chown=65532:65532 LICENSE /var/lib/wrongendpoint/NOTICE
USER 65532:65532
EXPOSE 8080
ENV WE_LISTEN_ADDR=:8080
HEALTHCHECK --interval=15s --timeout=4s --start-period=20s --retries=3 CMD ["/usr/local/bin/wrongendpoint-server", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/wrongendpoint-server"]
CMD ["serve"]

# ---- runtime: no shell, no package manager, non-root user
FROM ${RUNTIME_IMAGE}
LABEL org.opencontainers.image.title="WrongEndpoint" \
      org.opencontainers.image.description="Webhook engineering and API debugging platform" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /out/wrongendpoint-server /usr/local/bin/wrongendpoint-server
COPY --from=build /out/wrongendpoint /usr/local/bin/wrongendpoint
COPY LICENSE NOTICE THIRD_PARTY_NOTICES.md /usr/share/doc/wrongendpoint/
COPY --chown=65532:65532 LICENSE /var/lib/wrongendpoint/NOTICE
USER nonroot:nonroot
EXPOSE 8080
ENV WE_LISTEN_ADDR=:8080
HEALTHCHECK --interval=15s --timeout=4s --start-period=20s --retries=3 CMD ["/usr/local/bin/wrongendpoint-server", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/wrongendpoint-server"]
CMD ["serve"]
