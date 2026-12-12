# gocache

`gocache` is a unified Go gateway for pull-through package and container caches. The public GitHub repository is [`2kfi/gocahcer`](https://github.com/2kfi/gocahcer), using that exact name as requested.

## Current implementation

The gateway lives in [`gateway/`](gateway/) and preserves the existing OCI implementation in [`OCI/`](OCI/). It currently supports:

- OCI Distribution API routing under `/v2` and `/v2/`.
- Pacoloco-backed repository routing under `/pacman/repos/{arch}/{repo}/...`.
- Optional apt-cacher-ng routing under `/apt/`.
- Optional devpi/PyPI routing under the configured devpi index path (by default `/root/pypi/`).
- Explicit architecture and repository validation, plus path validation on all package-cache proxy routes.

Pacoloco, apt-cacher-ng, and devpi remain independently maintained caching backends. The gateway translates and routes requests; it does not implement a second package cache.

See the gateway configuration in [`gateway/gocache.yaml`](gateway/gocache.yaml) and the existing OCI documentation in [`OCI/docs/`](OCI/docs/).

## APT integration

Run an apt-cacher-ng service on the same network as the gateway and configure:

```yaml
apt:
  backend: http://apt-cacher-ng:3142
  prefix: /apt/
  strip_prefix: true
```

The gateway removes the public `/apt/` prefix before forwarding. The remaining path uses apt-cacher-ng's documented mirror-style URL layout, where the requested mirror hostname follows the cache server address.

For example, a Debian client can use a source entry like:

```text
deb http://packages.example.test:8080/apt/deb.debian.org/debian bookworm main
```

The mirror hostname and repository path after `/apt/` are forwarded unchanged (after safe per-segment URL decoding). Keep the APT sources in this URL-prefix mode; do not combine it with a separate APT HTTP proxy setting.

## PyPI integration

Run a devpi-server instance with its default `root/pypi` mirror initialized, then configure:

```yaml
pypi:
  backend: http://devpi:3141
  prefix: /root/pypi/
  outside_url: https://packages.example.test
```

The devpi path is preserved, including its `+simple` and `+f` endpoints. The optional `outside_url` is sent as `X-outside-url` so devpi can generate links using the public gateway origin rather than its private backend address.

Configure pip to use the gateway:

```bash
python -m pip config set global.index-url https://packages.example.test/root/pypi/+simple/
```

Use a valid HTTPS endpoint for real deployments. The example domain above is a placeholder.

## Backend configuration

APT and PyPI are opt-in: if their `backend` values are omitted, those routes remain disabled and return 404. The existing OCI and Pacman routes do not require these services.

The public prefixes are configurable, must be absolute paths ending in `/`, and may not overlap each other or the reserved OCI/Pacman routes. Backend URLs must be absolute HTTP(S) URLs without embedded credentials.

## Planned work

The following work is still planned and is not implemented yet:

- TLS multiplexing on a shared public port.
- OCI historical tag aliases and recursive retention.

## Container image

Build the current gateway image locally:

```bash
docker build -t gocache:local .
```

Run it with the OCI cache stored in a volume:

```bash
docker run --rm -p 8080:8080 \
  -v gocache-oci:/var/lib/regproxy \
  gocache:local
```

The gateway listens on port `8080`. The container config expects Pacoloco at `http://pacoloco:9129` when Pacman routes are used. Configure the optional APT and PyPI backend URLs to match the names reachable on your container network.

## CI and CD

GitHub Actions workflows are included:

- [`CI`](.github/workflows/ci.yml) tests and vets both Go modules and builds the container image without pushing it.
- [`CD`](.github/workflows/cd.yml) tests the project and publishes the image to GitHub Container Registry as `ghcr.io/2kfi/gocahcer`.

The CD workflow publishes `latest` from `main`, branch tags, semantic version tags, and commit SHA tags.
