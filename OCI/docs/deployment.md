# Deployment

regproxy serves plain HTTP. Terminate TLS in front of it. That keeps certificate
handling in one place and means regproxy never reloads a certificate.

## Docker Compose

```bash
docker compose up -d --build
```

The bundled `docker-compose.yaml` runs with a read-only root filesystem, all
Linux capabilities dropped, and a volume for the store. Uploads stage into a
tmpfs, so the store volume is the only thing written.

Check it came up:

```bash
curl -fsS http://127.0.0.1:5000/v2/ -o /dev/null && echo ok
curl -fsS http://127.0.0.1:9090/metrics | head
```

## Caddy

Caddy needs no configuration for TLS:

```
dockerreg.lan.hostname {
    reverse_proxy 127.0.0.1:5000 {
        # Required. Without it Caddy buffers responses, which reintroduces the
        # exact latency this proxy exists to remove.
        flush_interval -1
    }
}
```

## Nginx

```nginx
server {
    listen 443 ssl;
    http2 on;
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

`proxy_buffering off` and `proxy_request_buffering off` are the two that matter
most. With them on, nginx accumulates the whole layer before forwarding the
first byte, which is precisely the behaviour being removed.

## Docker client

```json
// /etc/docker/daemon.json
{
  "registry-mirrors": ["https://dockerreg.lan.hostname"]
}
```

```bash
sudo systemctl restart docker
docker run python:3.14                              # via the mirror
docker run dockerreg.lan.hostname/ghcr.io/foo/bar:1  # via an explicit prefix
```

Note that `registry-mirrors` only applies to Docker Hub. Other upstreams need the
prefixed form, which is why both are documented here.

## systemd

```ini
# /etc/systemd/system/regproxy.service
[Unit]
Description=regproxy
After=network-online.target
Wants=network-online.target

[Service]
Type=notify
User=regproxy
Group=regproxy
ExecStart=/usr/local/bin/regproxy -config /etc/regproxy/regproxy.yaml
Restart=on-failure
RestartSec=5s

# The store is the only writable path.
StateDirectory=regproxy
ReadWritePaths=/var/lib/regproxy
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
RestrictSUIDSGID=true

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now regproxy
```

## Filesystem notes

**Put the store on a filesystem that supports `rename` atomically** — ext4, xfs,
btrfs, zfs. Every write lands in a temporary file and is renamed into place,
which is what makes a partially-written object impossible to observe. NFS
without proper locking will not give the guarantees the design relies on.

**Do not disable `fsync`.** It is what makes a committed blob durable across a
power loss. Removing it trades a rare crash for silent corruption.

**On a rotational disk**, `store.max_size` is the important setting. LRU
eviction with a hard cap bounds the damage a pull spike can do; an age floor
alone cannot, because a burst can fill the volume long before anything ages out.

## Resource requirements

Memory stays flat regardless of layer size: blobs stream to disk and are never
buffered whole. A 256 KiB copy buffer is in use per concurrent transfer, so a
thousand concurrent pulls costs roughly 250 MiB. Disk usage is governed by
`store.max_size` and eviction policy.