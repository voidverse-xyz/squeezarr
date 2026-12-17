<div align="center">

<img src="assets/logo.svg" alt="Squeezarr logo" width="120" />

# Squeezarr

**Self-hosted video transcoding manager.** Point it at a media library and it scans,
probes, and transcodes files with `ffmpeg` according to rules you configure — then lets
you review and apply the results from a clean dashboard.

![License](https://img.shields.io/badge/license-GPL--3.0-blue)
![Node](https://img.shields.io/badge/node-%E2%89%A522-339933?logo=node.js&logoColor=white)
![Next.js](https://img.shields.io/badge/frontend-Next.js-000000?logo=next.js&logoColor=white)
![Express](https://img.shields.io/badge/backend-Express-000000?logo=express&logoColor=white)
![MongoDB](https://img.shields.io/badge/store-MongoDB-47A248?logo=mongodb&logoColor=white)
![ffmpeg](https://img.shields.io/badge/engine-ffmpeg-007808?logo=ffmpeg&logoColor=white)

</div>

---

## Features

- 🎬 **Automated** — drop files in your media directory; Squeezarr scans, probes, and
  transcodes them for you.
- 🧩 **Rule-driven** — you decide which files get transcoded and how, with configurable
  per-codec/format settings. Non-matching files are left untouched.
- 🖥️ **Dashboard** — review files, jobs, storage savings, and transcode workers; pause a
  single worker or the whole pipeline with one click.
- ↔️ **Safe by default** — keep the transcode beside the original, or replace it in place.
- 📈 **Scales with your hardware** — add worker containers to transcode more files at once.
- 📦 **One container** — ships with its own database; no external services to set up.

## Screenshots

The dashboard — files, queue and worker stats, storage savings, and per-file transcode results:

![Squeezarr dashboard](assets/screenshots/dashboard.png)

Transcode workers, with live CPU/memory and per-worker pause:

![Workers](assets/screenshots/workers.png)

Settings — general options and the rule-driven transcode profiles:

![Settings](assets/screenshots/settings.png)

## Media protection

Before accepting an encode, the monitor uses FFprobe to decode and count frames in both files.
It checks duration, video frame coverage and audio, video and subtitle stream counts. This adds
CPU and disk reads on the monitor. Profiles that intentionally remove tracks can fail verification.
The checks can detect incomplete media but cannot guarantee visual quality.

Replacement requires a verified output and the same source file used for the encode. The monitor
compares device, inode, size and high-resolution timestamps. A remount or metadata change can
require a fresh encode. Outputs created before these checks remain on disk and require a fresh
encode before replacement. The media filesystem must support hard links. Squeezarr keeps a
temporary backup during replacement and reconciles interrupted replacements at startup.
Keep independent backups of irreplaceable media.

Requeue keeps earlier outputs. A retry uses a numbered filename if an earlier output occupies
the requested name. Use the file details to remove unwanted copies. Stopped files stay stopped
across restarts until you requeue them.

## Requirements

- **Docker** or **Podman** — the image bundles everything it needs (Node, `ffmpeg`, and the
  database).
- A directory of video files to point it at.

## Configuration

| Variable                 | Required on      | Purpose                                                            |
| ------------------------ | ---------------- | ------------------------------------------------------------------ |
| `SQUEEZARR_PASSWORD`     | Main by default  | Admin password for the web UI and API.                             |
| `SQUEEZARR_PASSWORDLESS` | Optional on main | Set to `true` and omit the admin password to allow public access.  |
| `SQUEEZARR_RUNNER_TOKEN` | Main and runners | Authorizes runner WebSocket connections.                           |
| `HOST_IP`                | Runner only      | Hostname or IP address of the main instance.                       |
| `MONITOR_PORT`           | Runner only      | Main-instance port when it differs from the default `3000`.        |
| `NODE_NAME`              | Main or runner   | Friendly name shown in the Workers view; defaults to the hostname. |

Use different values for `SQUEEZARR_PASSWORD` and `SQUEEZARR_RUNNER_TOKEN`. Runner-only
instances need the runner token but must not receive the admin password.

### Passwordless access

Anyone who can reach a passwordless monitor has full access to the dashboard and API,
including settings and media operations. Use this mode only on a trusted network.

To enable it, remove `SQUEEZARR_PASSWORD` from the main service and its environment files.
Set `SQUEEZARR_PASSWORDLESS: "true"` in the service's Compose `environment` section and
recreate the container. Keep `SQUEEZARR_RUNNER_TOKEN` set on the monitor and all runners.
A nonempty admin password always takes precedence. Without either a password or explicit
passwordless access, the monitor refuses to start.

### Storage

The image runs as uid/gid 1000 and does not change ownership of mounted storage.

- **`/config`** stores the database and application settings. Persist it only on the main instance.
  The recommended named volume works without host-directory preparation. If you use a bind mount
  instead, create the host directory before starting Squeezarr and grant the container user permission
  to create, modify, and remove its contents.
- **`/data`** contains the media library. The main instance and every runner must see the same files at
  the same paths. Their container user needs read access to source files and write plus directory-search
  access wherever Squeezarr creates, renames, or removes outputs. Grant access through suitable host
  ownership, group membership, or ACLs; Squeezarr never recursively changes media-library ownership.

Rootless container engines can map uid/gid 1000 to different host IDs, and mandatory access controls
such as SELinux can impose additional mount-label requirements. Configure the bind mount for the
container engine and host policy you use rather than assuming host uid 1000 is always the mapped user.

## Installation

Most users should deploy the published `voidversexyz/squeezarr:latest` image.

### Docker Compose

#### Main instance

Create a `compose.yaml`:

```yaml
services:
    squeezarr:
        image: voidversexyz/squeezarr:latest
        ports:
            - "3000:3000"
        environment:
            SQUEEZARR_PASSWORD: "<choose-an-admin-password>"
            SQUEEZARR_RUNNER_TOKEN: "<choose-a-runner-token>"
        volumes:
            - squeezarr-config:/config
            - ./data:/data
        restart: unless-stopped
        stop_grace_period: 40s

volumes:
    squeezarr-config:
```

#### Runner-only instance

On a runner host, create a separate `compose.yaml`:

```yaml
services:
    squeezarr-runner:
        image: voidversexyz/squeezarr:latest
        environment:
            HOST_IP: "<main-host-or-ip>"
            SQUEEZARR_RUNNER_TOKEN: "<same-runner-token-as-main>"
            NODE_NAME: "runner-1"
        volumes:
            - ./data:/data
        tmpfs:
            - /config
        healthcheck:
            disable: true
        restart: unless-stopped
        stop_grace_period: 40s
```

### Docker run

Podman users can replace `docker` with `podman` in these commands.

#### Main instance

```bash
docker volume create squeezarr-config
docker run -d --name squeezarr --stop-timeout 40 -p 3000:3000 \
    -e SQUEEZARR_PASSWORD='<choose-an-admin-password>' \
    -e SQUEEZARR_RUNNER_TOKEN='<choose-a-runner-token>' \
    -v squeezarr-config:/config \
    -v "${PWD}/data:/data" \
    voidversexyz/squeezarr:latest
```

Open **http://localhost:3000**.

#### Runner-only instance

```bash
docker run -d --name squeezarr-runner --stop-timeout 40 --no-healthcheck \
    --tmpfs /config \
    -e HOST_IP=<main-host-or-ip> \
    -e SQUEEZARR_RUNNER_TOKEN='<same-runner-token-as-main>' \
    -e NODE_NAME=runner-1 \
    -v "${PWD}/data:/data" \
    voidversexyz/squeezarr:latest
```

## Development

### Docker Compose

Build the development image and start the main service with source watching:

```bash
export SQUEEZARR_PASSWORD='<choose-an-admin-password>'
export SQUEEZARR_RUNNER_TOKEN='<choose-a-runner-token>'
docker compose up --build --watch app
```

Open **http://localhost:3001**. To add local runners:

```bash
docker compose --profile runner up --build --scale runner=3
```

### Production image

Build the hardened production image locally with either container engine:

```bash
podman build -t squeezarr -f Containerfile .
# or
docker build -t squeezarr -f Containerfile .
```

Use `squeezarr` in place of the published image name in the installation examples above.

## License

[GPL-3.0](LICENSE).
