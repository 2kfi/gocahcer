# Architecture

## Request flow

```
dockerd ──HTTPS──▶ reverse proxy ──HTTP──▶ regproxy ──HTTPS──▶ Docker Hub / ghcr.io
```

The reverse proxy terminates TLS. regproxy speaks plain HTTP on a private
network, which keeps certificate handling in one place and means regproxy never
needs to reload a certificate.

## Package layout

| Package | Responsibility |
|---|---|
| `internal/digest` | Content-addressable digests, parsing and validation |
| `internal/route` | Parses `/v2/...` paths and decides which upstream serves them |
| `internal/store` | The on-disk OCI store: blobs, manifests, tags, access times |
| `internal/upstream` | Talking to remote registries: token auth, retry, pacing |
| `internal/fetch` | Cache-miss handling, single-flight, prefetch, negative cache |
| `internal/api` | The HTTP surface: reads, writes, uploads |
| `internal/auth` | htpasswd verification for the write path |
| `internal/gc` | Space reclamation with reference marking and an age floor |
| `internal/metrics` | Prometheus exposition |
| `internal/config` | Configuration and environment overrides |

Dependencies flow one way: `api` depends on `fetch`, which depends on `store`
and `upstream`. Nothing depends on `api`, so the protocol layer can change
without touching the cache.

## A blob read, end to end

1. `api` parses the path and resolves it to `(upstream, repository, digest)`.
2. It asks `store` whether the digest is present.
3. Present: the file is served with `http.ServeContent`, which handles `Range`,
   conditional requests and `HEAD` in one place.
4. Absent: `fetch.EnsureBlob` runs under a single-flight key derived from the
   digest alone.
5. The winning caller streams upstream straight into `store.CreateBlob`, which
   hashes as it writes.
6. `Commit` verifies the hash matches the requested digest, fsyncs, and renames
   the file into place. Only now is the blob visible to anyone.
7. Every waiter opens the finished file. No fetched bytes are held in memory,
   so this behaves identically for a 5 KB layer and a 5 GB one.

The single-flight key is the digest with no repository or upstream component.
Blobs are immutable and global, so the same layer pulled through two
repositories, or through two different upstreams, is one download.

## A push, end to end

1. `POST /v2/<repo>/blobs/uploads/` opens a session and returns a `Location`.
2. `PATCH` streams chunks into a temporary file. The session survives a dropped
   connection so the client resumes from the last acknowledged byte.
3. `PUT ...?digest=<d>` verifies the received bytes hash to `d`, moves the file
   into the store atomically, and records the association with the repository.
4. `PUT /v2/<repo>/manifests/<ref>` verifies the manifest hashes to its
   reference and that **every blob it names is already present**, then stores it
   and binds the tag.

That last check matters: a manifest naming a blob we do not hold is exactly how
a registry ends up serving `manifest blob unknown` to its own clients.

## Routing

One rule: if the first path segment names a configured upstream, that upstream
serves the request and the segment is stripped. Otherwise the default upstream
(Docker Hub) serves it.

```
/v2/library/python/manifests/3.14   → Docker Hub, repo "library/python"
/v2/docker.io/library/python/...    → Docker Hub, repo "library/python"
/v2/ghcr.io/foo/bar/manifests/v1    → ghcr.io,   repo "foo/bar"
```

Both spellings of a Hub image reach the same cache entry. In the store, a
repository is namespaced by its canonical upstream name, so `ghcr.io/foo/bar`
and `docker.io/foo/bar` cannot collide even though their paths match.

## Storage layout

A valid OCI image layout, readable by `oras`, `crane` and `skopeo` directly.

```
/var/lib/regproxy/
├── oci-layout
├── access.json                            blob access times, for LRU eviction
├── blobs/sha256/<aa>/<digest>             content-addressed, immutable
├── manifests/sha256/<aa>/<digest>         raw manifest bytes
├── manifests/sha256/<aa>/<digest>.type    media type sidecar
├── repositories/<upstream>/<repo>/tags.json
└── .upload-*                              in-progress uploads
```

The two-character directory fan-out keeps any single directory from accumulating
millions of entries, which degrades lookups badly on ext4 and btrfs.

## Consistency model

| Data | Lifetime | Can it go stale? |
|---|---|---|
| Blob by digest | Forever, until collected | No. Content is immutable and verified on the way in. |
| Manifest by digest | Forever, until collected | No. |
| Tag → digest | `tag_ttl` (10s) | Yes, bounded by the TTL. |
| "Not found" upstream | `negative_ttl` (30s) | Yes, bounded by the TTL. |

So `docker pull image@sha256:...` is always exact, and a cached tagged version
is served from disk even if upstream later deletes the tag. The only staleness
the system introduces is how long a moved or newly-created tag stays invisible,
and it is bounded by configuration.

## Concurrency

- **Single-flight** collapses concurrent fetches of one digest to one upstream
  request.
- **Detached fetch contexts**: a shared fetch outlives the client that started
  it, because the other waiters and the cache still need it. A cancelled caller
  returns immediately rather than waiting for work it no longer wants.
- **In-flight refcounts** stop garbage collection from deleting a blob that is
  being streamed.
- **Pacing** is a per-upstream token bucket, so a burst of cache misses is not
  seen as abuse by a public registry.
- **Semaphores** bound upstream fetches and client responses independently, so a
  thousand clients pulling cannot open a thousand upstream connections.