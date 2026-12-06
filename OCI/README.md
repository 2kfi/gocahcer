# regproxy

An OCI pull-through cache that is itself a real registry.

It speaks the OCI Distribution API, keeps a content-addressed store on disk, and
treats public upstreams as a fallback consulted only on a cache miss. The local
store is primary: a blob is downloaded at most once, then served from disk
indefinitely.

```
dockerd ──HTTPS──▶ your reverse proxy ──HTTP──▶ regproxy ──HTTPS──▶ Docker Hub
                                                              └────▶ ghcr.io
```

## What it fixes

| Problem with pulling straight from a registry | What regproxy does |
|---|---|
| Every pull re-downloads every byte | Content is cached by digest and served from local disk |
| N clients pulling one image means N downloads | Single-flight: concurrent pulls of a digest share one upstream fetch |
| `:latest` and `:3.14` are the same bytes but are not deduped until mid-pull | Everything below the manifest is digest-keyed, so it is stored once |
| A cold pull discovers layers one at a time, each costing a round trip | Prefetch: the manifest names every layer, so they are fetched in the background |
| Upstream re-hashes blobs as it serves them | Verified once, on the way into the cache |
| Tag listing is paginated and throttled | Pages are walked with large requests and the merged list is cached |
| A name that does not resolve repeats its round trips | Negative caching, briefly, for confirmed upstream 404s |
| Connections are not reused | Tuned transport with warm pools per upstream |
| Garbage collection can delete live blobs | Collection skips referenced and in-flight blobs, with an age floor |
| The cache fills the disk on a small volume | LRU eviction against a configurable size cap |
| Anonymous pulls burn a rate limit on every request | The limit is spent once per blob, not once per pull |
| An interrupted pull starts over | `Range` support makes it resumable |
| Registries serve anonymous clients a 401 for repos they cannot see | Reported as not-found, which is what it means to the client |
| Pushes need a real registry | Full OCI write path, authenticated, into the same store |

## Pushing

Writes are off until accounts exist. That is deliberate — a registry that
accepts anonymous pushes is a registry anyone who can reach the port can
publish to.

```bash
regproxy htpasswd -o /etc/regproxy/htpasswd alice

docker login dockerreg.lan.hostname
docker tag myapp:dev dockerreg.lan.hostname/team/myapp:dev
docker push dockerreg.lan.hostname/team/myapp:dev
```

Everyone else pulls it with no credentials:

```bash
docker pull dockerreg.lan.hostname/team/myapp:dev
```

Reads never require authentication. That is the point of a shared cache.

## Client setup

Two ways in, both hitting the same process.

**Mirror — short names for Docker Hub:**

```json
// /etc/docker/daemon.json
{ "registry-mirrors": ["https://dockerreg.lan.hostname"] }
```

```bash
docker run python:3.14
docker run alpine:latest
```

**Prefix — any upstream, including ghcr.io:**

```bash
docker run dockerreg.lan.hostname/docker.io/library/python:3.14
docker run dockerreg.lan.hostname/ghcr.io/foo/bar:v1
```

### How routing works

One rule: if the first path segment names a configured upstream, that upstream
serves the request and the segment is stripped. Otherwise the request belongs to
the default upstream (Docker Hub).

```
/v2/library/python/manifests/3.14   → Docker Hub, repo "library/python"
/v2/docker.io/library/python/...    → Docker Hub, repo "library/python"
/v2/ghcr.io/foo/bar/manifests/v1    → ghcr.io,   repo "foo/bar"
```

Both spellings of a Hub image land on the same cache entry, and a repository
name is namespaced by upstream in the store so `ghcr.io/foo/bar` and
`docker.io/foo/bar` cannot collide.

## Build and run

```bash
go build -o regproxy ./cmd/regproxy

./regproxy -config regproxy.yaml -validate   # check the config
./regproxy -config regproxy.yaml             # run
```

Flags override the file and the environment: `-listen`, `-root`, `-log-level`.

Or with Docker:

```bash
docker compose up -d --build
```

## Configuration

See `regproxy.yaml` for a documented example. The settings that matter most:

| Setting | Default | Meaning |
|---|---|---|
| `store.root` | `/var/lib/regproxy` | Cache location |
| `tag_ttl` | `10s` | How long a tag→digest mapping is trusted |
| `store.unreferenced_ttl` | `168h` | Age floor before an orphan blob can be collected |
| `gc_interval` | `6h` | Background collection cadence |
| `limits.max_upstream_concurrent` | `32` | Cap on simultaneous upstream fetches |
| `limits.rate_burst` / `rate_per_second` | `8` / `4` | Pacing of upstream fetches |

### Private upstreams

Public registries use anonymous bearer tokens and need no configuration. An
upstream that requires credentials takes a token file:

```yaml
upstreams:
  - name: ghcr.io
    host: ghcr.io
    token_file: /etc/regproxy/ghcr.token   # contents: ghp_xxx
```

The file is read at startup. A config file is often readable by more than its
owner, which is why a path is preferred over an inline secret.

### The only staleness

Tag→digest mappings are revalidated after `tag_ttl`. Everything keyed by digest
is immutable and never expires.

So `docker pull image@sha256:...` is always exact, and once a tagged version is
cached it is served from disk even if upstream later deletes the tag. The cost of
a moved tag staying invisible is bounded by `tag_ttl`.

## Reverse proxy

regproxy serves plain HTTP; terminate TLS in front of it.

```nginx
server {
    listen 443 ssl;
    server_name dockerreg.lan.hostname;

    ssl_certificate     /etc/letsencrypt/live/dockerreg.lan.hostname/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/dockerreg.lan.hostname/privkey.pem;

    # Large layers are normal; do not cap request bodies.
    client_max_body_size 0;

    location / {
        proxy_pass http://127.0.0.1:5000;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # Buffering would reintroduce the exact latency this proxy removes.
        proxy_buffering off;
        proxy_request_buffering off;

        # A multi-gigabyte layer on a slow link is a legitimately long request.
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }
}
```

With Caddy, TLS needs no configuration at all:

```
dockerreg.lan.hostname {
    reverse_proxy 127.0.0.1:5000 {
        flush_interval -1
    }
}
```

## On-disk layout

A valid OCI image layout, so `oras`, `crane` and `skopeo` can inspect it
directly.

```
/var/lib/regproxy/
├── oci-layout
├── blobs/sha256/<aa>/<digest>          content-addressed, immutable
├── manifests/sha256/<aa>/<digest>      raw manifest bytes
├── manifests/sha256/<aa>/<digest>.type media type sidecar
└── repositories/<upstream>/<repo>/tags.json   tag → {digest, fetched_at}
```

Writes land in a temporary file, are fsynced, then renamed into place. A blob is
never visible until it is complete, so an interrupted write or a crash cannot
leave a truncated object that would be served as valid.

## Documentation

| Document | Covers |
|---|---|
| [docs/architecture.md](docs/architecture.md) | Request flow, package layout, storage layout, consistency model |
| [docs/configuration.md](docs/configuration.md) | Every setting, file and environment, with tuning notes |
| [docs/deployment.md](docs/deployment.md) | Reverse proxy, Docker, systemd, filesystem requirements |
| [docs/operations.md](docs/operations.md) | Pushing, monitoring, troubleshooting, backups |
| [docs/design.md](docs/design.md) | Why the unusual decisions were made |

## Design notes

**Verification at the boundary.** A blob is admitted to the store only if its
bytes hash to the digest that was requested, checked as the data streams to disk.
Manifests are stored under their computed digest, never under a claimed one.

**Single-flight without buffering.** Concurrent callers join one upstream fetch,
which writes straight to disk. They then each open the finished file. No fetched
bytes are held in memory, so this works identically for a 5KB layer and a 5GB
one.

**Detached fetch contexts.** A shared fetch outlives the client that started it,
because the other waiters and the cache both still need it. But a cancelled
caller returns immediately rather than waiting for work it no longer wants.

**GC cannot race a pull.** Three independent guards: blobs named by a stored
manifest are never candidates, blobs with a live in-flight reference are never
candidates, and an unreferenced blob must age past `unreferenced_ttl` before it
can be collected.

## Testing

```bash
go test ./...              # unit and integration, all in-process
go test -race ./...        # race detector
./scripts/e2e.sh           # read path, against real Docker Hub and ghcr.io
./scripts/push-test.sh     # write path, against a running instance
```

The suite asserts on upstream request counts rather than timings, so it is
stable on slow machines. Both end-to-end scripts verify every blob against its
digest rather than just checking for a 200.

## Status

Working:

- Content-addressed OCI store with atomic writes and refcounting
- Read path: `/v2/`, catalog, tags, manifests, blobs
- Write path: uploads, manifests, deletes, cross-repository blob mounts
- htpasswd authentication on writes, with live reload
- Read-through with token auth, retry, backoff and pacing
- Upstream credentials via `token_file`
- Single-flight fetch coalescing, blob prefetch, negative caching
- `Range` / resume support
- Refcounted garbage collection with an age floor and a size cap
- Prometheus metrics

Not built:

- Clustered mode. Single-flight and refcounts are per-process, so two instances
  sharing a store would not coalesce with each other.
- GC of orphaned manifests. Manifests are removed on delete, but a manifest
  whose image is no longer tagged is kept until its blobs age out.