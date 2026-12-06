# Documentation

- [Architecture](architecture.md) — how a request flows through the proxy
- [Configuration](configuration.md) — every setting, file and environment
- [Deployment](deployment.md) — reverse proxy, Docker, systemd
- [Operations](operations.md) — running it day to day, pushes, troubleshooting
- [Design notes](design.md) — why the unusual decisions were made

## Quick start

```bash
# Build
go build -o regproxy ./cmd/regproxy

# Create a push account
echo -e "alice\nmypassword" | ./regproxy htpasswd -o /etc/regproxy/htpasswd alice

# Run
./regproxy -config regproxy.yaml
```

Point Docker at it:

```json
// /etc/docker/daemon.json
{ "registry-mirrors": ["https://dockerreg.lan.hostname"] }
```

Then `docker run python:3.14` works, and
`docker run dockerreg.lan.hostname/ghcr.io/foo/bar:v1` works for other upstreams.