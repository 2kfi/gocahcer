# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src

COPY OCI/go.mod OCI/go.sum ./OCI/
COPY gateway/go.mod gateway/go.sum ./gateway/
RUN cd gateway && go mod download

COPY OCI ./OCI
COPY gateway ./gateway
RUN cd gateway && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gocache ./cmd/gocache

FROM alpine:3.23
RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -g 10001 gocache && \
    adduser -D -H -u 10001 -G gocache gocache && \
    mkdir -p /var/lib/regproxy && \
    chown gocache:gocache /var/lib/regproxy

COPY --from=build /out/gocache /usr/local/bin/gocache
COPY OCI/regproxy.yaml /etc/gocache/oci.yaml
COPY gateway/docker/gocache.yaml /etc/gocache/gocache.yaml

USER gocache
WORKDIR /var/lib/regproxy
VOLUME ["/var/lib/regproxy"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/v2/ >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/gocache"]
CMD ["-config", "/etc/gocache/gocache.yaml"]
