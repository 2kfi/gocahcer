# gocache

`gocache` is a unified Go gateway for pull-through package and container caches. The public GitHub repository is [`2kfi/gocahcer`](https://github.com/2kfi/gocahcer), using that exact name as requested.

## Current implementation

The gateway lives in [`gateway/`](gateway/) and preserves the existing OCI implementation in [`OCI/`](OCI/). The gateway currently supports:

- OCI Distribution API routing under `/v2` and `/v2/`.
- Pacoloco-backed repository routing under `/pacman/repos/{arch}/{repo}/...`.
- Explicit architecture and repository validation, including x86_64-only multilib by default.
- Protection against encoded path traversal in public Pacman routes.

Pacoloco remains an independently maintained backend. The gateway translates the public Pacman route into Pacoloco's native `/repo/...` route and does not add a second package cache.

See the gateway configuration in [`gateway/gocache.yaml`](gateway/gocache.yaml) and the existing OCI documentation in [`OCI/docs/`](OCI/docs/).

## Planned work

The following work is planned but is not implemented yet:

- apt-cacher-ng integration.
- pip caching.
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

The gateway listens on port `8080`. The current image expects a Pacoloco service reachable at `http://pacoloco:9129` when Pacman routes are used.

## CI and CD

GitHub Actions workflows are included:

- [`CI`](.github/workflows/ci.yml) tests and vets both Go modules and builds the container image without pushing it.
- [`CD`](.github/workflows/cd.yml) tests the project and publishes the image to GitHub Container Registry as `ghcr.io/2kfi/gocahcer`.

The CD workflow publishes `latest` from `main`, branch tags, semantic version tags, and commit SHA tags.
