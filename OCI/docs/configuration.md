# Configuration

Configuration comes from three layers, each overriding the one before:

1. **Built-in defaults** — sensible for a single-user deployment.
2. **The YAML file** — whatever is set wins.
3. **The environment** — wins over the file.

The environment wins because that is what a deployment can change per host
without editing a file baked into an image.

The config file may be absent entirely; regproxy then runs on defaults plus
environment.

## Top level

| File key | Environment variable | Default | Meaning |
|---|---|---|---|
| `listen` | `REGPROXY_LISTEN` | `:5000` | Address the registry binds |
| `store.root` | `REGPROXY_STORE_ROOT` | `/var/lib/regproxy` | Cache location |
| `store.max_size` | `REGPROXY_STORE_MAX_SIZE` | `0` (unlimited) | Size cap |
| `store.unreferenced_ttl` | `REGPROXY_STORE_UNREFERENCED_TTL` | `168h` | Age floor before collection |
| `default_upstream` | `REGPROXY_DEFAULT_UPSTREAM` | `docker.io` | Serves unprefixed requests |
| `tag_ttl` | `REGPROXY_TAG_TTL` | `10s` | How long a tag→digest mapping is trusted |
| `negative_ttl` | `REGPROXY_NEGATIVE_TTL` | `30s` | How long an upstream 404 is remembered |
| `prefetch` | `REGPROXY_PREFETCH` | `true` | Background-fetch a manifest's blobs |
| `prefetch_max` | `REGPROXY_PREFETCH_MAX` | `8` | Background fetches per resolution |
| `fetch_timeout` | `REGPROXY_FETCH_TIMEOUT` | `30m` | Bound on one upstream fetch |
| `gc_interval` | `REGPROXY_GC_INTERVAL` | `6h` | Collection cadence, `0` disables |
| `metrics.listen` | `REGPROXY_METRICS_LISTEN` | `127.0.0.1:9090` | Prometheus endpoint |
| `auth.htpasswd_file` | `REGPROXY_AUTH_HTPASSWD_FILE` | none | Enables the write path |

## Limits

| File key | Environment variable | Default |
|---|---|---|
| `limits.max_blob_bytes` | `REGPROXY_MAX_BLOB_BYTES` | `0` (unlimited) |
| `limits.max_upstream_concurrent` | `REGPROXY_MAX_UPSTREAM_CONCURRENT` | `32` |
| `limits.max_client_concurrent` | `REGPROXY_MAX_CLIENT_CONCURRENT` | `512` |
| `limits.rate_burst` | `REGPROXY_RATE_BURST` | `8` |
| `limits.rate_per_second` | `REGPROXY_RATE_PER_SECOND` | `4` |

## Upstreams

```yaml
upstreams:
  - name: docker.io          # local namespace and accepted path prefix
    host: registry-1.docker.io
    scheme: https
    prefix_aliases: [index.docker.io, registry-1.docker.io]
    token_file: /etc/regproxy/ghcr.token   # optional
    username: ""             # optional, basic auth
    password: ""             # optional
    insecure: false          # optional, skip TLS verification
```

`name` is the store namespace and the path prefix clients use. `host` is the
registry actually contacted.

### Per-upstream environment variables

Derived from the upstream name by upper-casing and replacing non-alphanumerics
with `_`, prefixed with `UPSTREAM_`:

```
docker.io  →  REGPROXY_UPSTREAM_DOCKER_IO_TOKEN_FILE
ghcr.io    →  REGPROXY_UPSTREAM_GHCR_IO_TOKEN_FILE
```

Recognised: `_TOKEN_FILE`, `_USERNAME`, `_PASSWORD`, `_HOST`, `_INSECURE`.

This exists so a secret can live in the environment or a mounted secret rather
than in a config file that is often readable by more than its owner.

`insecure: true` requires that upstream to be the only one configured, because
the HTTP transport is shared. regproxy refuses to start otherwise rather than
silently accepting unverified certificates for every upstream.

## Sizes

Anywhere a size is accepted, a human-readable value works:

```yaml
max_size: 200GB
max_size: 512MiB
max_size: 1073741824      # bytes also fine
```

Accepted suffixes: `B`, `K`/`KB`/`KiB`, `M`/`MB`/`MiB`, `G`/`GB`/`GiB`, `T`/`TB`/`TiB`.
Binary suffixes are powers of 1024; without `i` they are powers of 1000.

## Durations

Go duration syntax: `30s`, `10m`, `1h30m`, `168h`.

## Validating

```bash
regproxy -config regproxy.yaml -validate
```

Checks the file and the environment together and reports what is wrong, naming
the offending variable. It is also run during the Docker build, so a malformed
shipped config fails there rather than at deploy time.

## Tuning notes

**On a small or slow disk**, set `store.max_size`. It is the setting that
actually protects you: an age floor alone cannot save a volume that fills in the
time it takes anything to age out. Eviction is least-recently-used, so hot
images survive and cold ones are reclaimed.

**On a fast link with many clients**, raise `limits.max_upstream_concurrent` and
`rate_per_second`. The defaults are conservative because they are tuned to be a
polite guest on a public registry. If you are fronting a private upstream, you
can be far more aggressive.

**With prefetch on**, the first pull of an image costs one manifest round trip
and then serves layers from disk. `prefetch_max` bounds the background work; set
it to the largest layer count your images realistically have.