# Design notes

The decisions here that would look surprising from the outside, and what they buy.

## Nothing is visible until it is complete

Every write goes to a temporary file, is fsynced, then `rename(2)`d into place.
The rename is the only externally visible step: before it the destination does
not exist, after it the destination is complete.

This is why an interrupted push or a `kill -9` cannot leave a truncated blob that
gets served as if it were valid. There is no window in which a partially
written object is reachable.

## Content is verified at the boundary

A blob enters the store only if the bytes actually written hash to the digest
that was requested, checked as the data streams to disk. Manifests are stored
under their *computed* digest, never under a claimed one.

This is what makes caching safe in the presence of a compromised or misbehaving
upstream or client. The cost is one SHA-256 pass, which is negligible next to
the network transfer it accompanies.

## Single-flight without buffering

Concurrent pulls of the same digest join one upstream fetch. That fetch writes
straight to disk; every waiter then opens the finished file.

The alternative — fetching into memory so it can be shared — caps out at the
memory available and forces a copy per waiter anyway. Streaming to disk means
the deduplication is free and works identically for a 5 KB layer and a 5 GB one.

Measured: 24 concurrent pulls of a cold 28 MiB layer produce exactly one
upstream request and serve 683 MiB to clients.

## Fetch contexts are deliberately detached

A shared fetch outlives the client that started it.

If the first client disconnects mid-download, aborting would fail the pull for
every other waiter and waste the bytes already transferred. So the fetch context
is derived with `context.WithoutCancel`, plus a bounded timeout so a wedged
upstream cannot pin a single-flight key forever.

But the *caller* still gets its own cancellation: a client that has gone away
returns immediately instead of waiting for work it no longer wants. Both
properties matter, and they are implemented in different places — hence the
`DoChan` plus `select` in `EnsureBlob`.

## Garbage collection cannot race a pull

Stock registries produce `manifest blob unknown` on images that demonstrably
exist, because a collector deleted a blob a pull was still resolving. Four
independent guards close that here:

1. Only manifests the store actually holds count as references.
2. A blob with a live in-flight reference is never a candidate.
3. An unreferenced blob must age past `store.unreferenced_ttl` first, which
   covers the window where a manifest has named a blob but is not yet stored.
4. The in-flight state is re-checked immediately before each delete, because
   that is exactly the window where a concurrent pull would otherwise begin
   reading a file about to vanish.

## The size cap overrides the age floor, deliberately

When the store is over `store.max_size`, eviction proceeds even past the age
floor.

This is a real trade. The age floor exists to protect in-flight pulls, and
overriding it feels like weakening that. But "wait seven days" is not a recovery
strategy for a full disk, and an operator who set a size limit was told a
guarantee. Only blobs no manifest names and nobody is reading are eligible even
then, so live content is still never at risk.

When the store cannot be brought under the cap because everything remaining is
referenced, it logs a warning naming the likely remedies rather than silently
staying over.

## Access times are tracked in memory

For least-recently-used eviction we need to know when each blob was last
*served*. The filesystem cannot tell us: `mtime` is when the blob was written,
and `atime` is typically mounted `noatime` or `relatime`.

So it is tracked in memory — two map assignments per served blob — and persisted
periodically rather than per request. Writing file metadata on each read would
cost an fsync per blob read, which on a rotational disk can exceed the read it
is recording.

Persistence matters more than it looks: without it, a restart resets every blob
to "never seen" and the first collection pass refuses to collect anything.

## The tag index is namespaced by upstream

`ghcr.io/foo/bar` and `docker.io/foo/bar` are unrelated images that happen to
share a path. Storing them under the same key would serve one when the other was
asked for.

Every repository is keyed by its canonical upstream name plus its path. Aliases
collapse onto the canonical name at the routing layer, so `index.docker.io` and
`docker.io` are one repository rather than two that could drift apart.

## Routing is one rule, not two code paths

If the first path segment names a configured upstream, that upstream serves the
request and the segment is stripped. Otherwise the default upstream does.

This makes the registry-mirror path (`docker run python:3.14`) a special case
of the general prefixed path rather than a separate mechanism. Adding a new
upstream is one config entry, and it cannot break the existing ones because
there is no ordering or precedence to get wrong.

## Cursor pagination cannot be parallelised

The tag aggregator walks pages sequentially. That is not laziness.

The distribution spec paginates with a `last` cursor rather than an offset, so
the cursor for page N is the last tag of page N-1, which is not known until N-1
returns. There is no way to request pages out of order. A fan-out would work
against an offset-based API and is simply not possible here.

What the aggregator does fix is requesting large pages, merging into one sorted
list, and caching that list — so repeat listings cost nothing.

## The byte-counting wrapper preserves `io.ReaderFrom`

Wrapping a `ResponseWriter` to count bytes is the obvious way to get accurate
cache statistics. The obvious wrapper is also wrong: `http.ServeContent` reaches
for `io.ReaderFrom` to use `sendfile`, and hiding it forces a userspace copy of
every byte of every layer.

The wrapper implements `ReadFrom` and delegates. That cost one extra interface
to keep, and avoided a regression that would have quietly undone a large part of
what this server exists for.

## The transport is shared, so `insecure` is refused with multiple upstreams

TLS verification is a transport setting, and there is one transport. Silently
accepting unverified certificates for every upstream because one of them asked
would be a security hole created by a convenience flag.

regproxy refuses to start in that configuration and says what to do instead.

## Error mapping preserves what a client needs to act on

| Situation | Response | Why |
|---|---|---|
| Upstream unreachable | `502` | The image may well exist; do not tell the client to stop. |
| Upstream refused credentials | `401` | An operator must know to add a token, not to debug the network. |
| Malformed repository name | `400 NAME_INVALID` | Tells the client the request was wrong, not that the image is missing. |
| Genuinely absent | `404` | With the spec's error envelope, so clients can parse it. |

The `502` versus `401` distinction was added after watching a real auth failure
get reported as "could not reach the upstream registry" during testing.

## Read-only is the default, not a mode

There is no "enable writes" flag. Writes require accounts in an htpasswd file,
and with no accounts the write path is *refused*.

A mode where the safe configuration is an explicit opt-in can be switched off by
one typo, and nobody notices until someone publishes something they did not mean
to.