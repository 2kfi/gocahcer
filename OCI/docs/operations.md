# Operations

## Pushing images

The write path is off until accounts are configured. That is deliberate: a
registry that accepts anonymous pushes is a registry anyone who can reach the
port can publish to.

```bash
# Create the file. Passwords are read from the terminal without echoing; with no
# terminal available they come from stdin, which suits scripts.
regproxy htpasswd -o /etc/regproxy/htpasswd alice
```

```yaml
auth:
  htpasswd_file: /etc/regproxy/htpasswd
```

```bash
# Or from the environment, keeping the secret out of the file entirely.
REGPROXY_AUTH_HTPASSWD_FILE=/run/secrets/regproxy-htpasswd
```

The file is re-read when it changes, checked at most once every 30 seconds, so
adding a teammate does not need a restart.

Then:

```bash
docker login dockerreg.lan.hostname
docker tag myapp:dev dockerreg.lan.hostname/team/myapp:dev
docker push dockerreg.lan.hostname/team/myapp:dev
```

Anyone else on the team pulls it with no credentials:

```bash
docker pull dockerreg.lan.hostname/team/myapp:dev
```

Reads never require authentication. That is the point of a shared cache.

Both `bcrypt` and legacy SHA-1 htpasswd hashes are accepted, so an existing
`htpasswd` file works unchanged.

## Monitoring

```bash
curl -fsS http://127.0.0.1:9090/metrics
```

The metrics worth alerting on:

| Metric | What it tells you |
|---|---|
| `regproxy_blob_cache_hit_ratio` | Whether the cache is doing its job. Sustained low values mean images are being pulled cold. |
| `regproxy_upstream_requests_total` | Should collapse toward zero once images are warm. |
| `regproxy_upstream_errors_total` | Upstream trouble. A rise here means failures are reaching clients. |
| `regproxy_auth_failures_total` | Failed push attempts. A sustained rate means someone is fighting the auth. |
| `regproxy_store_bytes` | Disk usage against `store.max_size`. |
| `regproxy_gc_bytes_reclaimed_total` | Reclamation working. Zero while the store is near the cap is a problem. |
| `regproxy_prefetched_blobs_total` | Prefetch effectiveness. Zero means it is disabled or everything is already warm. |

## Housekeeping

Garbage collection runs on `gc_interval`. It removes only blobs that

1. no stored manifest names,
2. have no in-flight reader, and
3. have been unreferenced longer than `unreferenced_ttl`.

Trigger one manually:

```bash
kill -USR1 $(pidof regproxy)   # not yet wired; use the scheduler
```

Or for a quick answer on disk usage, the store breaks it down on demand:

```bash
curl -fsS http://127.0.0.1:9090/metrics | grep regproxy_store_
```

## Troubleshooting

### Pulls are slow

Check the cache hit ratio first.

```bash
curl -fsS http://127.0.0.1:9090/metrics | grep hit_ratio
```

A low ratio with high `prefetched_blobs_total` means images are being pulled
cold and prefetch is not keeping up. Raise `prefetch_max`, or check that the
upstream rate limiter is not the bottleneck (`rate_per_second`, default 4 — that
is deliberately slow for a public registry).

### 401 from the proxy

The client is pushing, not pulling, and credentials are wrong or absent.

```bash
docker logout dockerreg.lan.hostname
docker login dockerreg.lan.hostname
```

### 405 on a push

The write path is disabled: no `auth.htpasswd_file`, or the file has no
accounts. regproxy logs a warning at startup saying so.

```bash
regproxy htpasswd -o /etc/regproxy/htpasswd alice
chmod 600 /etc/regproxy/htpasswd
```

### 404 for a blob that exists

The manifest resolves but the blob is not in the store. Check whether
collection removed it, and whether `store.max_size` is evicting content you
still need:

```bash
grep regproxy_store_bytes /tmp/metrics.txt
grep regproxy_gc /tmp/metrics.txt
```

Raising `store.unreferenced_ttl` widens the grace period; raising
`store.max_size` stops the eviction entirely.

### 502 with "could not reach the upstream registry"

The upstream is unreachable, or refused our credentials.

- 502 for an unreachable host: check DNS and egress.
- 502 caused by auth: check the log for `upstream authorization failed`. Some
  registries, ghcr.io included, serve only public packages anonymously. Set
  `token_file` on that upstream.

### 401 from an upstream in the log

Same as above: that upstream needs credentials.

## Backups

The store is a plain OCI layout, so a backup is a file copy:

```bash
docker run --rm -v regproxy-store:/data -v "$PWD":/backup alpine \
  tar czf /backup/regproxy-$(date +%F).tar.gz -C /data .
```

For a read-only registry, losing the cache costs nothing but a cold start. For
images your team has pushed and nobody else has, the store is the only copy —
copy it somewhere, or mirror those repositories to a second regproxy.

`crane` and `oras` can read it directly:

```bash
crane manifest dockerreg.lan.hostname/team/myapp:dev
```