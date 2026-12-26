# fs — File Up/Down Servers

Two small file-exchange services deployed on the Koishi cluster, plus their
manifests, build scripts, and deployment entrypoint.

- **upserver** — a Go upload UI/API that writes uploaded files to a mounted
  directory (`/files`).
- **downserver** — a Go static file server that serves the same data over HTTP
  with optional JSON directory listing and no authentication of its own.

They are commonly paired so that files uploaded through `upserver` can be
downloaded from `downserver` (for example the `cksns` instance pair shares the
host path `/mnt/runtime-data-app/commondata/downserver/cksns`).

```text
fs/
├── deploy.sh                    # Runs upserver/ and downserver/ deploy scripts
├── upserver/
│   ├── build.sh                 # Kaniko build + rollout restart of fs-upserver-cksns
│   ├── deploy.sh                # Applies upserver manifests with my-k8s-deploy
│   ├── Dockerfile               # Go 1.24 build, scratch image
│   ├── k8s.app.yaml
│   ├── k8s.app.cksns.yaml
│   └── code/
│       ├── main.go              # Go upload server (stdlib only)
│       ├── go.mod               # Module definition
│       ├── templates/upload.html
│       └── static/default.css
└── downserver/
    ├── build.sh                 # Kaniko build + rollout restart of private/cksns
    ├── deploy.sh                # Applies downserver manifests with my-k8s-deploy
    ├── Dockerfile               # Go 1.24 build, distroless-style scratch image
    ├── k8s.app.yaml
    ├── k8s.app.private.yaml
    ├── k8s.app.cksns.yaml
    └── main.go                  # Go static file / listing server
```

## Deployment topology

| Manifest | Workload | Listens / data | Exposure |
|---|---|---|---|
| `upserver/k8s.app.yaml` | `fs-upserver` (1 replica) | PVC `juicefs-files` subPath `warehouse/upserver/default` → `/files` | Ingress `p.<domainx>` with Basic Auth + 2 GB request buffer |
| `upserver/k8s.app.cksns.yaml` | `fs-upserver-cksns` (1 replica) | hostPath `/mnt/runtime-data-app/commondata/downserver/cksns` → `/files` | Ingress `upserver-cksns.<domainx>` (SSO) and `upserver-cksns.home4p.<domainx>` |
| `downserver/k8s.app.yaml` | `fs-downserver` (1 replica) | hostPath `/mnt/runtime-data-app/commondata/downserver/__default__` → `/data/default` | Ingress `downserver.<domainx>` at `/` |
| `downserver/k8s.app.cksns.yaml` | `fs-downserver-cksns` (1 replica) | same `cksns` hostPath → `/data/cksns`, root `/data` | Ingress `downserver.<domainx>` at `/cksns/` |
| `downserver/k8s.app.private.yaml` | `fs-downserver-private` (1 replica) | hostPath `/mnt/runtime-data-app/commondata/downserver/private` → `/data/private` | ClusterIP Service only; no Ingress |

All workloads are pinned to node `nur` and use the `default` namespace.
`deploy.sh` applies all five manifests. `upserver/build.sh` builds
`cloudpublic/default/fs-upserver:latest` and restarts `fs-upserver-cksns`.
`downserver/build.sh` builds `cloudpublic/default/fs-downserver:latest` and
restarts `fs-downserver-private` and `fs-downserver-cksns`.

## upserver

Go HTTP server (`upserver/code/main.go`), exposed on port 80.

The template and static CSS are embedded into the binary with `go:embed`. The
server has no third-party dependencies, and incoming multipart uploads are
streamed directly to disk.

### Environment variables

| Variable | Default | Meaning |
|---|---|---|
| `UPSERVER_PUBLIC_ADDR` | `:80` | Listen address |
| `UPSERVER_UPLOAD_DIR` | `/files` | Root directory for uploaded files |
| `SHOW_URL` | `false` | When `true`, include downloadable `urls` in upload responses |
| `ROOT_URL` | empty | Base URL prepended to relative paths when building `urls` (e.g. `https://downserver.<domainx>/cksns`) |
| `UPSERVER_ALLOWED_SUBDIRS` | empty | Comma-separated allowlist of upload subdirectories. Empty means no subdir allowlist restriction |
| `UPSERVER_ALLOWED_ROOT` | `true` | Set to `false` to reject uploads with no subdirectory |

### Routes

| Method | Path | Description |
|---|---|---|
| `GET` | `/ok` | Health probe, returns `OK` |
| `GET` | `/` | Upload page (`templates/upload.html`) |
| `POST` | `/` | Upload one or more files via multipart field `file`, optional `?subdir=<path>` |
| `GET` | `/static/<path>` | Serves embedded static assets (`default.css`) |

Validation rules:

- `subdir` is stripped of leading/trailing `/`; any `..` segment is rejected
  with `400`.
- Uploading to the root is rejected with `403` when `UPSERVER_ALLOWED_ROOT=false`.
- When `UPSERVER_ALLOWED_SUBDIRS` is set, only listed subdirectories are accepted.
- Filenames are sanitized to ASCII letters, digits, `.`, `_`, and `-`, with
  whitespace runs collapsed to `_`; empty sanitized names are skipped.
- Success response: `{"status":"success","files":[...]}` plus, when `SHOW_URL=true`,
  `"urls":["<ROOT_URL>/<relative-path>", ...]`.
- Errors are JSON with `status: "failed"` and `message` (`400`, `403`, `500`).

The upload page renders a dropdown when `UPSERVER_ALLOWED_SUBDIRS` is set and a
free-text subdirectory input otherwise; the selected directory is appended to the
form action as `?subdir=`.

## downserver

Go HTTP server (`downserver/main.go`), port 80 by default
(`DOWNSERVER_PUBLIC_ADDR` overrides the listen address).

### Required environment variables

| Variable | Values | Meaning |
|---|---|---|
| `DOWNSERVER_DIR_ROOT` | path | Filesystem root that is served; the process exits if unset or empty |
| `DOWNSERVER_ENABLE_LIST` | `true` / `false` | Enables the JSON listing API; any other value aborts startup |

### Routes

| Method | Path | Description |
|---|---|---|
| `GET` | `/ping` | Health probe, returns `OK\n` |
| `GET` | `/` and any path | Serves the matching file under `DOWNSERVER_DIR_ROOT`; directories return `403` |
| `GET` | `/__api__/list` or `/<dir>/__api__/list` | JSON directory listing (when enabled) |

Listing response shape:

```json
{
  "path": "cksns/forma",
  "entries": [
    {"path": "example.pdf", "type": "file", "size": 1234, "modified": "2026-01-01T00:00:00Z"},
    {"path": "nested", "type": "directory", "modified": "2026-01-01T00:00:00Z"}
  ]
}
```

Listing details: entries are walked recursively up to 20 levels deep, symlinks are
skipped, and `path` is relative to the requested directory. `404` is returned when
listing is disabled or the directory does not exist; `400` for paths escaping the
root or pointing at a file. Every served path is checked to remain inside the
configured root.

## Build and deploy

```bash
./upserver/build.sh     # build fs-upserver image, restart fs-upserver-cksns
./downserver/build.sh   # build fs-downserver image, restart private/cksns
./deploy.sh             # apply all manifests
```

Images are built in-cluster via Kaniko (`my-k8s-build-image`) and manifests are
applied with `my-k8s-deploy`. Tacet placeholders in manifests are rendered at
deploy time; secrets such as the `upserverbasicauth` password stay in Vaultwarden.

For local upserver testing:

```bash
cd upserver/code
UPSERVER_PUBLIC_ADDR=127.0.0.1:8080 UPSERVER_UPLOAD_DIR=/tmp/upserver-files go run .
```
