# syntax=docker/dockerfile:1

# Web and Go stages run on the build platform; Go cross-compiles for each target
# because the Server is CGO-free (modernc.org/sqlite).
FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /src/duckyard-web
COPY duckyard-web/package.json duckyard-web/package-lock.json ./
RUN npm ci
COPY duckyard-web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS server
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY schemas/ schemas/
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags='-s -w' -o /out/duckyard-server ./cmd/duckyard-server

FROM alpine:3.24
# Git and OpenSSH serve Marketplace pulls. tini reaps processes that Git or SSH
# leave behind when a pull is cancelled.
RUN apk add --no-cache ca-certificates git openssh-client tini \
    && addgroup -S -g 10001 duckyard \
    && adduser -S -D -H -u 10001 -G duckyard -h /nonexistent -s /sbin/nologin duckyard \
    && install -d -m 0700 -o duckyard -g duckyard /var/lib/duckyard-server
COPY --from=server /out/duckyard-server /usr/local/bin/duckyard-server
COPY --from=web /src/duckyard-web/dist/ /usr/local/share/duckyard/web/
COPY catalog/ /usr/local/share/duckyard/catalog/
ENV DUCKYARD_LISTEN=:8443 \
    DUCKYARD_STATE_DIR=/var/lib/duckyard-server \
    DUCKYARD_CATALOG_DIR=/usr/local/share/duckyard/catalog \
    DUCKYARD_WEB_DIR=/usr/local/share/duckyard/web
USER duckyard
EXPOSE 8443
ENTRYPOINT ["/sbin/tini", "--", "duckyard-server"]
