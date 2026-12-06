# syntax=docker/dockerfile:1
#
# Requires BuildKit (the default in Docker 23 and newer). The RUN steps use
# --mount=type=cache, which the legacy builder does not understand.

# Build stage.
#
# The build runs against a pinned Go version and produces a static binary, so the
# runtime image carries no toolchain and no libc dependency.
FROM golang:1.27-alpine AS build

WORKDIR /src

# Dependencies are copied first so the module cache layer survives source edits.
# Without this, every code change re-downloads the whole dependency tree.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ARG VERSION=dev
ARG BUILD_DATE=unknown

# CGO is off so the result is fully static; the trimpath and -s -w flags keep it
# small and stop it leaking build paths into stack traces.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.buildDate=${BUILD_DATE}" \
    -o /out/regproxy ./cmd/regproxy

# Verify the configuration file parses in the build, so a malformed shipped
# config fails here rather than at deploy time.
RUN /out/regproxy -config regproxy.yaml -validate


# Runtime stage.
FROM alpine:3.20

# Certificates are needed to verify upstream TLS. Without them every pull fails
# with a certificate error.
RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -u 10001 -h /var/lib/regproxy regproxy

COPY --from=build /out/regproxy /usr/local/bin/regproxy
COPY --from=build /src/regproxy.yaml /etc/regproxy/regproxy.yaml

# The store is the only writable path, so a read-only root filesystem still works.
RUN mkdir -p /var/lib/regproxy && chown -R regproxy:regproxy /var/lib/regproxy

USER regproxy
WORKDIR /var/lib/regproxy

EXPOSE 5000 9090

VOLUME ["/var/lib/regproxy"]

ENV REGPROXY_LISTEN=":5000" \
    REGPROXY_STORE_ROOT="/var/lib/regproxy" \
    REGPROXY_METRICS_LISTEN="127.0.0.1:9090"

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:5000/v2/ || exit 1

ENTRYPOINT ["/usr/local/bin/regproxy"]
CMD ["-config", "/etc/regproxy/regproxy.yaml"]