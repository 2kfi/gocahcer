# regproxy

An OCI pull-through cache that is itself a real registry.

## What it is

A single Go binary that speaks the OCI Distribution Spec, keeps a real content-addressed
OCI store on disk, and treats public upstreams (Docker Hub, ghcr.io) as read-through
fallback.

The local store is primary. A blob is fetched upstream at most once, then lives on local
disk and is served from there indefinitely.

## Client access

Two paths, both hitting the same binary:

```bash
# 1. Hub images, via daemon mirror — short names
docker run python:3.14

# 2. Explicit prefix, works for any upstream
docker run dockerreg.lan.hostname/docker.io/library/python:3.14
docker run dockerreg.lan.hostname/ghcr.io/foo/bar:v1
```

`daemon.json`:
```json
{ "registry-mirrors": ["https://dockerreg.lan.hostname"] }
```

### Routing rule

The first path segment names the upstream.

- No prefix → Docker Hub (`/v2/library/python/...` → `registry-1.docker.io`)
- `/v2/docker.io/...` → Docker Hub
- `/v2/ghcr.io/...` → ghcr.io

One rule, both access paths.

## Problems being fixed

1. No cache — every pull re-downloads every byte
2. No single-flight — N concurrent pulls of one image = N downloads
3. `:latest` vs `:3.14` — same digest, not deduped until mid-pull
4. HTTP/1.1 upstream, no multiplexing
5. Connection churn — upstream handshake per request
6. Tag listing — 100 per page, serialized, throttled upstream
7. Serve-time re-hash of every blob byte on every read
8. GC deletes live blobs → `manifest blob unknown`
9. Rate limits — anonymous Hub pulls counted per IP
10. Half-downloads wasted — no resume

## Architecture

```
clients
  │ HTTPS (reverse proxy terminates)
  ▼
regproxy :5000
  ├── api/       OCI Distribution API v2
  ├── store/     content-addressed OCI store, refcounts
  ├── upstream/  multi-registry resolver + token auth + retry
  ├── flight/    digest-keyed fetch coalescing
  ├── gc/        refcounted collector
  └── metrics/   Prometheus
  ▼
registry-1.docker.io / ghcr.io   (on cache miss only)
```

Standard library + `golang.org/x/net/http2`, `golang.org/x/sync/singleflight`.

## On-disk layout

```
/var/lib/regproxy/
├── oci-layout                       {"imageLayoutVersion":"1.0.0"}
├── blobs/sha256/<aa>/<digest>       immutable
├── manifests/sha256/<aa>/<digest>   raw bytes + media type sidecar
├── tags/<escaped-repo>.json         tag -> {digest, fetched_at}
└── tmp/                             partial writes
```

Writes: tmp → fsync → `rename(2)`. Atomic. A blob is never visible until complete.

Repo names escaped per OCI spec (`/` → `_`) so paths cannot escape the root.

## Implementation order

1. **store** — blob/manifest/tag persistence, atomic writes, refcounts
2. **read path** — `/v2/` GET/HEAD from store only
3. **upstream** — token auth, retry, backoff, rate limit
4. **read-through** — miss → fetch → cache → serve
5. **single-flight** — one upstream fetch per digest
6. **tag listing** — parallel page fetch + merge
7. **write path** — uploads, mounts, manifest PUT/DELETE, auth
8. **gc** — mark/sweep with in-flight refcounting
9. **ops** — systemd unit, reverse proxy config, Prometheus, benchmarks

Steps 1–6 are the read-only mirror and are independently useful.

## Verification

- `crane` / `skopeo` against the endpoint, both access forms
- concurrent-pull test: upstream request count stays 1 per digest
- kill -9 mid-blob → no corrupt blob ever served
- GC under load → zero `manifest blob unknown`