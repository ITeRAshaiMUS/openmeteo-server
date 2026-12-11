# syntax=docker/dockerfile:1
#
# Mentari server image: the Go server (every MODE) plus the built web client (client/dist).
# One image for all services; MODE picks what runs (all | backend | collector | alerts).
#
# The web client lives in another repo (open-meteo-app, workspace "client"). Default source:
# git fetch of CLIENT_REPO at CLIENT_REF. The repo is private, so pass a GitHub token as the
# build secret CLIENT_GIT_TOKEN (on Railway: a service variable of that name).
#
#   docker build --secret id=CLIENT_GIT_TOKEN,env=GH_TOKEN -t mentari .
#
# Local checkout instead (no token, no network for the source):
#
#   docker build --build-context client-local=../open-meteo-app \
#     --build-arg CLIENT_SRC=client-local -t mentari .
#
# Only the Go part: docker build --target go -t mentari-go .
# See docs/deploy.md.

ARG GO_VERSION=1.27
ARG NODE_VERSION=22
ARG ALPINE_VERSION=3.22
# Stage (or named build context) holding the open-meteo-app repo at its root.
ARG CLIENT_SRC=client-git

# ---------- Go build (first, so `--target go` works even without BuildKit) ----------
FROM golang:${GO_VERSION}-alpine AS go
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags='-s -w' -o /out/server . \
 && go build -trimpath -ldflags='-s -w' -o /out/ports-import ./cmd/ports-import \
 && go build -trimpath -ldflags='-s -w' -o /out/positions-backfill ./cmd/positions-backfill \
 && go build -trimpath -ldflags='-s -w' -o /out/voyage-backfill ./cmd/voyage-backfill

# ---------- client source: git fetch (default) ----------
FROM alpine:${ALPINE_VERSION} AS client-fetch
RUN apk add --no-cache git ca-certificates
ARG CLIENT_REPO=https://github.com/DEsiege/open-meteo-app.git
# Branch, tag or commit SHA. Pin a SHA for reproducible builds.
ARG CLIENT_REF=master
# Changes on every Railway deploy (Railway passes it when declared), so a moving CLIENT_REF
# (a branch) is fetched again instead of coming from the layer cache.
ARG RAILWAY_GIT_COMMIT_SHA
# Fallback when the builder cannot mount secrets: the token as a build arg. It stays in this
# stage's build cache only; the runtime image does not contain this stage.
ARG CLIENT_GIT_TOKEN
RUN --mount=type=secret,id=CLIENT_GIT_TOKEN \
    set -eu; \
    token="${CLIENT_GIT_TOKEN:-}"; \
    if [ -s /run/secrets/CLIENT_GIT_TOKEN ]; then token="$(cat /run/secrets/CLIENT_GIT_TOKEN)"; fi; \
    auth=""; \
    if [ -n "$token" ]; then \
      auth="AUTHORIZATION: basic $(printf 'x-access-token:%s' "$token" | base64 | tr -d '\n')"; \
    fi; \
    git init -q /src; cd /src; \
    if [ -n "$auth" ]; then \
      export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0="$auth"; \
    fi; \
    git fetch -q --depth 1 "$CLIENT_REPO" "$CLIENT_REF"; \
    git checkout -q FETCH_HEAD; \
    echo "client: $CLIENT_REPO $CLIENT_REF $(git rev-parse HEAD)"; \
    rm -rf .git

FROM scratch AS client-git
COPY --from=client-fetch /src /

# ---------- client build ----------
FROM ${CLIENT_SRC} AS client-src

FROM node:${NODE_VERSION}-alpine AS client
WORKDIR /app
COPY --from=client-src /package.json /package-lock.json ./
COPY --from=client-src /client/package.json client/
COPY --from=client-src /server/package.json server/
RUN npm ci --workspace client --include-workspace-root=false --no-audit --no-fund
COPY --from=client-src /client client
RUN rm -rf client/dist && npm run build --workspace client

# ---------- runtime ----------
FROM alpine:${ALPINE_VERSION}
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 mentari \
 && mkdir -p /app/tile-cache \
 && chown mentari:mentari /app/tile-cache
WORKDIR /app
COPY --from=go /out/server /out/ports-import /out/positions-backfill /out/voyage-backfill /app/
COPY --from=client /app/client/dist /app/client/dist
# Listen port per MODE: all/backend PORT (4000); collector COLLECTOR_PORT, else PORT, else 8091;
# alerts ALERTS_PORT, else PORT, else 8092. Platforms (Railway) also probe /health themselves.
RUN printf '%s\n' '#!/bin/sh' \
  'case "$(echo "${MODE:-all}" | tr "[:upper:]" "[:lower:]")" in' \
  '  collector) p="${COLLECTOR_PORT:-${PORT:-8091}}" ;;' \
  '  alerts) p="${ALERTS_PORT:-${PORT:-8092}}" ;;' \
  '  *) p="${PORT:-4000}" ;;' \
  'esac' \
  'exec wget -q -T 5 -O /dev/null "http://127.0.0.1:${p}/health"' > /app/healthcheck \
 && chmod 0755 /app/healthcheck
ENV CLIENT_DIST=/app/client/dist \
    TILE_CACHE_DIR=/app/tile-cache
USER mentari
EXPOSE 4000
HEALTHCHECK --interval=30s --timeout=6s --start-period=30s --retries=3 CMD ["/app/healthcheck"]
CMD ["/app/server"]
