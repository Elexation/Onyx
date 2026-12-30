# Onyx

Self-hosted, single-admin file browser and sharing platform.

Go backend, SvelteKit frontend, SQLite storage. Dark mode only. Ships as a single binary or Docker container.

## Quick Start

### Docker Compose (recommended)

```bash
docker compose up -d
```

Open `http://localhost:8080`. To use a different port:

```bash
ONYX_PORT=3000 docker compose up -d
```

The first visit asks for a setup code before it creates the admin account, so nobody else who reaches a fresh install can claim it. Onyx prints the code to its log at startup (`docker logs onyx`, look for `setup_code=`); it changes on every restart until setup is done and stops working once the admin exists. For automated installs, set `ONYX_SETUP_TOKEN` to your own code instead.

### Storage Layout

All application state lives under a single `store/` directory beside the compose file:

```
store/
  data/        user files
  config/      database and TLS certificates
  cache/       thumbnails, transcode output, upload staging
  .trash/
  .versions/
```

Keep these on one mount. Finishing an upload hardlinks the file from `cache/` into `data/`, and deleting a file renames it into `.trash/`. Docker treats separate bind mounts as separate filesystems, so splitting them turns each into a full copy with no error. Onyx warns at startup when upload hardlinking fails; a split-off `.trash/` or `.versions/` degrades without a warning.

Upgrading from a release that mounted these separately (rebuild, since the old image has no `/store` working directory):

```bash
docker compose down
mkdir -p store
mv data config .trash .versions store/
mv .cache store/cache
docker compose up -d --build
```

If you built the image from this folder after the move to `store/`, older builds may have copied `store/` into Docker's build cache. Clear it with `docker builder prune` (and `docker image prune` on the legacy builder).

### Docker Run

```bash
docker run -d \
  --name onyx \
  -p 8080:8080 \
  -v ./store:/store \
  -e ONYX_DATA=/store/data \
  -e ONYX_CONFIG=/store/config \
  -e ONYX_CACHE=/store/cache \
  --stop-timeout 60 \
  --restart always \
  onyx:latest
```

### Forgotten Password

```bash
./onyx reset-password                                 # binary, from the server's working directory
docker exec -u 1000:1000 onyx /onyx reset-password    # Docker (use your PUID:PGID)
```

Prints a new random admin password and signs out every session. It reads the same `ONYX_CONFIG` as the server and is safe to run while the server is up. Log in with it, then change it in Settings.

### Login Limits

Each address is locked out briefly after 5 wrong passwords. On top of that, after 20 wrong passwords from browsers that have never signed in, Onyx makes all such browsers wait between attempts (10 seconds, rising to 30, then 60), wherever they connect from. A browser that has signed in before keeps a device cookie (one already signed in gets it the next time the app loads) and skips that shared wait, so someone guessing from many addresses cannot lock you out of browsers you already use. Changing the password or running `reset-password` clears the shared wait and invalidates every device cookie.

## Environment Variables

### Server

| Variable | Default | Description |
|----------|---------|-------------|
| `ONYX_PORT` | `8080` | Port the server listens on. With the bundled compose file it only sets the host-side port; the container keeps listening on 8080. |
| `ONYX_HTTPS` | `false` | Enable built-in HTTPS. Auto-generates a self-signed cert on first run. |
| `ONYX_TLS_CERT` | *(auto)* | Path to a custom TLS certificate. Must be set with `ONYX_TLS_KEY`. |
| `ONYX_TLS_KEY` | *(auto)* | Path to a custom TLS private key. Must be set with `ONYX_TLS_CERT`. |
| `ONYX_DOMAIN` | *(unset)* | Canonical hostname. Requests with a different `Host` header (e.g. an IP address) are 301-redirected to this domain. |
| `ONYX_HTTPS_REDIRECT` | `false` | Start a separate HTTP listener that redirects to HTTPS. Requires `ONYX_HTTPS=true`. |
| `ONYX_HTTPS_REDIRECT_PORT` | `80` | Port for the HTTP redirect listener. Map it in `ports:` (e.g. `"80:80"`). |
| `ONYX_PUBLIC_PORT` | *(listen port)* | Port visitors use to reach Onyx, for the HTTPS redirect. Set it when Docker maps a different host port; the bundled compose file already does. |
| `ONYX_TRUSTED_PROXY` | `false` | Trust `X-Forwarded-*` and `X-Real-IP` headers from the addresses in `ONYX_TRUSTED_PROXIES`. Enable when behind a reverse proxy (nginx, Caddy, Traefik). Also omits the internal port from domain redirects. |
| `ONYX_TRUSTED_PROXIES` | *(private ranges)* | Comma-separated IPs or CIDRs your reverse proxy connects from; forwarded headers from any other address are dropped. Defaults to loopback, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10` (Tailscale) and `fc00::/7`. Set it to your proxy's exact address. Requires `ONYX_TRUSTED_PROXY=true`. |
| `ONYX_REQUIRE_HTTPS` | `false` | Force `Secure` flag on cookies and emit HSTS headers regardless of connection type. Use when TLS is terminated at the proxy, not by Onyx. |

### Storage

| Variable | Default | Description |
|----------|---------|-------------|
| `ONYX_DATA` | `data` | Root directory for user files. |
| `ONYX_CONFIG` | `config` | Directory for the database and TLS certificates. |
| `ONYX_CACHE` | `.cache` | Directory for thumbnails, transcode output, and upload staging. |

Relative values resolve against the working directory, which is `/store` in the Docker image. Trash and versions are always `.trash` and `.versions` there and are not configurable.

### Transcoding

| Variable | Default | Description |
|----------|---------|-------------|
| `ONYX_HWACCEL` | `auto` | Hardware encoder preference: `auto`, `nvenc`, `qsv`, `vaapi`, `amf`, or `none` (software). |
| `ONYX_MAX_TRANSCODE_HEIGHT` | `2160` | Cap the highest ABR rung. One of `480`, `720`, `1080`, `1440`, `2160`. |
| `ONYX_TRANSCODE_CACHE_MAX` | `20GB` | Size limit for the transcode cache, e.g. `50GB` or `500MB` (units are powers of 1024). Past it, the oldest share-visitor and idle sessions are deleted first; videos you are watching are kept. `0` turns the limit off. |

### Docker

| Variable | Default | Description |
|----------|---------|-------------|
| `PUID` | `1000` | UID the server process runs as inside the container. |
| `PGID` | `1000` | GID the server process runs as inside the container. |

### Advanced

| Variable | Default | Description |
|----------|---------|-------------|
| `ONYX_VERSION_RETENTION_INTERVAL` | `24h` | How often the version retention sweep runs. |
| `ONYX_SETUP_TOKEN` | *(random)* | First-run setup code to use instead of a random one printed to the log, for automated installs. At least 16 characters, not counting spaces and hyphens. Ignored once the admin exists. |

## Hardware Video Acceleration

Onyx transcodes non-browser-native video on demand into an HLS ABR ladder
(2160p/1440p/1080p/720p/480p, capped by source height). By default it
probes for hardware encoders on startup and uses the best available;
when none are found it falls back to libx264 (software).

If the GPU isn't ready at startup (common after a reboot, since the driver
may initialize after the container starts), Onyx re-probes every 30 seconds
for up to 5 minutes and upgrades automatically, with no restart needed.

Encoder priority: **NVENC > QSV > VAAPI > AMF > libx264**.

### Intel / AMD

Add one line to your compose file:

```yaml
devices:
  - /dev/dri:/dev/dri
```

Or with `docker run`:

```bash
docker run -d --device /dev/dri:/dev/dri ... onyx:latest
```

No host-side driver installation is needed for most systems. The kernel
module (i915 for Intel, amdgpu for AMD) is auto-loaded, and the container
bundles the userspace VA-API drivers.

### NVIDIA

One-time host setup:

```bash
sudo apt install nvidia-container-toolkit
sudo nvidia-ctk runtime configure --runtime=docker
sudo systemctl restart docker
```

Then add `runtime: nvidia` to the service, and these two entries to its existing `environment:` list (a second `environment:` key is a YAML error; the bundled compose file has both commented out):

```yaml
runtime: nvidia
environment:
  # ...existing entries...
  - NVIDIA_VISIBLE_DEVICES=all
  - NVIDIA_DRIVER_CAPABILITIES=video,compute,utility
```

Or with `docker run`:

```bash
docker run -d --runtime=nvidia \
  -e NVIDIA_VISIBLE_DEVICES=all \
  -e NVIDIA_DRIVER_CAPABILITIES=video,compute,utility \
  ... onyx:latest
```

### Both GPUs

If your system has both (e.g. NVIDIA discrete + Intel iGPU), combine both
sections. Onyx will prefer NVENC (faster) and fall back to QSV or VAAPI if
NVENC fails its startup test. The NVIDIA runtime must be installed either
way, or Docker can't start the container.

### Configuration

Set `ONYX_HWACCEL` to force a specific encoder (`nvenc`, `qsv`, `vaapi`,
`amf`, `none`) or leave it as `auto` (default). See the environment
variables table above.

## Reverse Proxy

Onyx uploads use the tus resumable protocol: one long-lived request per
file, streamed to the cache directory as it arrives. nginx-based proxies
cap request body size and buffer the whole body before forwarding it,
which breaks large uploads. Three things must be true of any proxy in
front of Onyx:

- **No request body size limit.** Uploads are single long requests, and a
  proxy-side cap rejects large files with `413`.
- **No request buffering.** With buffering on, the proxy swallows the
  entire file before forwarding it, so the progress bar races to 100% and
  then stalls while the real upload happens.
- **`Host` and `X-Forwarded-Proto` forwarded**, plus
  `ONYX_TRUSTED_PROXY=true` on Onyx. Upload URLs are built from these
  headers, so without them clients are handed the internal host and port.
  It also keeps the internal port out of `ONYX_DOMAIN` redirects.

Set `ONYX_REQUIRE_HTTPS=true` as well when the proxy terminates TLS and
speaks plain HTTP to Onyx, so session cookies keep their `Secure` flag.

Removing the proxy's body cap leaves Onyx as the only place an upload size
can be bounded. Its own limit (`upload.max_size` in Settings) defaults to
100 GiB, which is also the highest value it accepts. Lower it before
widening the proxy if a single request that large would fill the disk.

With `ONYX_TRUSTED_PROXY=true`, Onyx keys its rate limiters on `X-Real-IP`
and falls back to the right-most `X-Forwarded-For` entry, but only for
connections from an address in `ONYX_TRUSTED_PROXIES`. From any other
address it drops the forwarded headers and logs a warning naming that
address, so a wrong proxy address shows up in the logs rather than as
shared lockouts or broken uploads. The proxy must still overwrite
`X-Real-IP` with the connecting address; if a client-supplied value
survives, the per-address lockout and rate limits can be bypassed by
varying the header.

Keep Onyx's own port unreachable except through the proxy. If the proxy
shares Onyx's Docker network, drop the `ports:` mapping; if it runs on the
host, publish `127.0.0.1:8080:8080`. Rootless Docker and Docker Desktop
hand outside connections to the container from Docker's own private
address, which the default trusted ranges include, so there set
`ONYX_TRUSTED_PROXIES` to your proxy's exact address.

### nginx

```nginx
location / {
    proxy_pass http://onyx:8080;
    proxy_http_version 1.1;

    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;

    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host $host;
    proxy_set_header X-Real-IP $remote_addr;

    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;
}
```

Nginx Proxy Manager already forwards the headers, but its global
`client_max_body_size` (2000m) rejects anything larger with a `413`, and
its per-host settings do not expose these directives. Paste the three
upload directives into the proxy host's **Advanced** tab.

### Caddy

Caddy streams request bodies, sets no body size limit, and manages
`X-Forwarded-For`, `X-Forwarded-Proto`, and `X-Forwarded-Host` itself,
ignoring client-supplied values for those three. It does not set
`X-Real-IP` and passes other client headers through untouched, so that one
has to be set explicitly or the rate limiters can be bypassed:

```caddyfile
onyx.example.com {
    reverse_proxy onyx:8080 {
        header_up X-Real-IP {remote_host}
    }
}
```

### Traefik

Traefik also streams and sets the forwarded headers by default, but
`readTimeout` covers reading an entire request body and defaults to 60
seconds in v3. Raise it on the entrypoint, or large uploads over slow
links get cut off mid-request:

```yaml
entryPoints:
  websecure:
    address: ":443"
    transport:
      respondingTimeouts:
        readTimeout: 3600s
```

### Live Updates

The file browser holds a Server-Sent Events connection on `/api/changes`.
Onyx sends `X-Accel-Buffering: no` for nginx, and Caddy and Traefik pass
`text/event-stream` through unbuffered. If your proxy buffers responses
anyway, disable it for that path or the file list stops updating live.

## Development

**Prerequisites:** Go 1.26+, Node.js 22+

```bash
# Install dependencies
go mod download
cd frontend && npm install && cd ..
mkdir -p data
go install github.com/air-verse/air@latest

# Run backend (air, hot reload on :8080) and frontend (Vite on :5173,
# proxies /api to :8080) together; Ctrl+C stops both
make dev

# Production build
make build
```

## Data Protection

`.versions/` and `.trash/` protect against accidental edits and deletions.
They are not ransomware protection. They live on the same disk with the same
permissions as your data.

For resilience against filesystem-level threats, use host-level protections:

- **ZFS/Btrfs snapshots**: read-only, inaccessible to userspace processes
- **Pull-based offsite backups**: backup server pulls from you; compromised host can't reach the backup target
- **S3/B2 with Object Lock**: immutable retention windows that even the account owner can't override

## License

Onyx is licensed under the GNU Affero General Public License v3.0 (AGPL-3.0-only). See [LICENSE](LICENSE) for the full text.

Copyright (C) 2026 Elexation

Onyx is network-served software, so the AGPL requires that anyone interacting with a modified instance over a network be able to obtain its source. The canonical source is available at <https://github.com/Elexation/Onyx>.
