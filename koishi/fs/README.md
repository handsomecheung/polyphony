# fs — File Up/Down Servers

Two small file-exchange services deployed on the Koishi cluster, plus their
manifests, build scripts, and deployment entrypoint.

- **upserver** — a Go upload UI/API that writes uploaded files to a mounted
  directory (`/files`).
- **downserver** — a Go static file server that serves the same data over HTTP
  with optional JSON directory listing and no authentication of its own.

They are commonly paired so that files uploaded through `upserver` can be
downloaded from `downserver`.

```text
fs/
├── deploy.sh                    # Runs upserver/ and downserver/ deploy scripts
├── upserver/
│   ├── build.sh                 # Kaniko build + rollout restart of default/fs-upserver and ck-prod/upserver
│   ├── deploy.sh                # Applies upserver manifests with my-k8s-deploy
│   ├── Dockerfile               # Go 1.24 build, scratch image
│   ├── k8s.app.yaml
│   ├── k8s.app.ckprod.yaml
│   └── code/
│       ├── main.go              # Go upload server (stdlib only)
│       ├── main_test.go         # Unit tests for upload server and agent API
│       ├── go.mod               # Module definition
│       ├── templates/
│       │   ├── upload.html
│       │   └── agent_docs.html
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
| `upserver/k8s.app.yaml` | `fs-upserver` (1 replica) | PVC `juicefs-files` subPath `warehouse/upserver/default` → `/files` | Ingress `p.<domainx>` with Basic Auth + 2 GB request buffer; Ingress `fs-upserver-upload-api` exposes `/agent/` (docs and Bearer-token upload API) |
| `upserver/k8s.app.ckprod.yaml` | `upserver` in `ck-prod` (1 replica) | PVC `ckprod-common` subPath `warehouse/upserver` → `/files` | Ingress `upserver.<domainc>` (SSO) and Ingress `upserver-upload-api` exposing `/agent/` (docs and Bearer-token upload API) |
| `downserver/k8s.app.yaml` | `fs-downserver` (1 replica) | hostPath `/mnt/runtime-data-app/commondata/downserver/__default__` → `/data/default` | Ingress `downserver.<domainx>` at `/` |
| `downserver/k8s.app.cksns.yaml` | `fs-downserver-cksns` (1 replica) | same `cksns` hostPath → `/data/cksns`, root `/data` | Ingress `downserver.<domainx>` at `/cksns/` |
| `downserver/k8s.app.private.yaml` | `fs-downserver-private` (1 replica) | hostPath `/mnt/runtime-data-app/commondata/downserver/private` → `/data/private` | ClusterIP Service only; no Ingress |

`downserver` workloads are pinned to node `nur` and use the `default` namespace.
`upserver` workloads use PVC storage without a `nodeSelector` (`fs-upserver` in
`default`, `upserver` in `ck-prod`).
`upserver` containers run as UID/GID 1000 (`runAsUser`/`runAsGroup`/`fsGroup`)
and listen on container port 8080 (the Service still exposes port 80). A
`fix-permissions` init container runs as root and chowns `/files` recursively
to `1000:1000` so existing root-owned uploads remain writable.
`deploy.sh` applies all five manifests. `upserver/build.sh` builds
`cloudpublic/default/fs-upserver:latest` and restarts `default/fs-upserver` and
`ck-prod/upserver`. `downserver/build.sh` builds
`cloudpublic/default/fs-downserver:latest` and restarts `fs-downserver-private`
and `fs-downserver-cksns`.

## upserver

Go HTTP server (`upserver/code/main.go`), Service exposed on port 80 and
container listening on port 8080 by default.

The template and static CSS are embedded into the binary with `go:embed`. The
server has no third-party dependencies, and incoming multipart uploads are
streamed directly to disk.

### Environment variables

| Variable | Default | Meaning |
|---|---|---|
| `UPSERVER_PUBLIC_ADDR` | `:8080` | Listen address |
| `UPSERVER_UPLOAD_DIR` | `/files` | Root directory for uploaded files |
| `SHOW_URL` | none (required) | `true` or `false`; when `true`, include downloadable `urls` in `POST /` browser responses (the agent API never includes `urls`) |
| `ROOT_URL` | empty | Base URL prepended to relative paths when building `urls` for `POST /` browser responses (e.g. `https://downserver.<domainx>/cksns`) |
| `UPSERVER_PAGEUP_ENABLED` | none (required) | `true` or `false`; enables the upload web page (`GET /`) and browser upload handler (`POST /`). When `false`, both return `404` |
| `UPSERVER_AGENTUP_ENABLED` | none (required) | `true` or `false`; enables the `/agent/` docs and upload API |
| `UPSERVER_AGENTUP_API_TOKEN` | none (required when enabled is `true`) | Bearer token for `/agent/api/v1/files` |

### Routes

| Method | Path | Description |
|---|---|---|
| `GET` | `/ok` | Health probe, returns `OK` |
| `GET` | `/` | Upload page (`templates/upload.html`) |
| `POST` | `/` | Upload one or more files via multipart field `file`, optional `?subdir=<path>` and `?prefix_timestamp=true|false` (default `false`) |
| `GET` | `/agent/docs` | Agent API documentation (HTML) for all APIs under `/agent/api/` |
| `POST` | `/agent/api/v1/files` | Agent API upload (one or more files); requires `Authorization: Bearer <UPSERVER_AGENTUP_API_TOKEN>` when enabled, otherwise same multipart contract as `/` (no `urls` in response) |
| `GET` | `/static/<path>` | Serves embedded static assets (`default.css`) |

The server exits at startup if `SHOW_URL`, `UPSERVER_PAGEUP_ENABLED`, or
`UPSERVER_AGENTUP_ENABLED` is unset, empty, or not `true` or `false`, or if
`UPSERVER_AGENTUP_ENABLED` is `true` and `UPSERVER_AGENTUP_API_TOKEN` is unset
or empty. When enabled is `false`, the token variable is optional.

### Agent upload API

`POST /agent/api/v1/files` is intended for programmatic clients such as AI
agents that run on the public internet. It accepts the same multipart payload
(`file` field, repeatable to upload multiple files in one request, optional
`?subdir=<path>` and `?prefix_timestamp=true|false`, defaulting to `false`) and
always returns JSON containing only `status` and `files` (no `urls` field,
regardless of `SHOW_URL`). When `prefix_timestamp=true`, saved filenames are
prefixed with the Tokyo local (JST, UTC+9) datetime in `YYYYMMDD-HHMMSS_` format
(for example `agents/20261226-193000_report.pdf`). Requests without a matching
`Authorization: Bearer <token>` header receive `401` JSON and
`WWW-Authenticate: Bearer`. The agent routes are only registered when
`UPSERVER_AGENTUP_ENABLED=true`.

`GET /agent/docs` serves an HTML usage page covering every API under
`/agent/api/` and is available without a token when the agent API is enabled.

Both `default/fs-upserver` and `ck-prod/upserver` enable the API
(`UPSERVER_AGENTUP_ENABLED=true`). `default/fs-upserver` reads its token from
the Vaultwarden item `upserver.agent-upload-api` in `DevOps/Koishi`, and
`ck-prod/upserver` reads its token from `upserver-ckprod.agent-upload-api` in
`DevOps/Koishi/CK/Prod` (create each item with a custom field `token` before
deploying). Each deployment has a dedicated Traefik `Ingress`
(`fs-upserver-upload-api` on `p.<domainx>`, `upserver-upload-api` on
`upserver.<domainc>`) that routes `/agent/` directly to the app without browser
Basic Auth or SSO, while retaining the IP-filter middleware and the 2 GB request
body middleware.

The optional `subdir` query argument selects the destination subdirectory; the
example below uses `?subdir=agents` to save under `agents/`. Omit `subdir` to
upload to the root directory.

Example:

```bash
curl -fsS -X POST "https://p.<domainx>/agent/api/v1/files?subdir=agents" \
  -H "Authorization: Bearer ${UPSERVER_AGENTUP_API_TOKEN}" \
  -F "file=@report.pdf" \
  -F "file=@notes.txt"
```

Validation rules:

- `subdir` is stripped of leading/trailing `/`; any `..` segment is rejected
  with `400`.
- Uploading to the root directory and any non-escaping subdirectory is allowed.
- Filenames are sanitized to ASCII letters, digits, `.`, `_`, and `-`, with
  whitespace runs collapsed to `_`; empty sanitized names are skipped. When
  `?prefix_timestamp=true` is passed, the sanitized name is additionally
  prefixed with the Tokyo local (JST, UTC+9) `YYYYMMDD-HHMMSS_` datetime.
- Success response for `POST /`: `{"status":"success","files":[...]}` plus, when
  `SHOW_URL=true`, `"urls":["<ROOT_URL>/<relative-path>", ...]`. The agent API
  returns only `status` and `files` and never includes `urls`.
- Errors are JSON with `status: "failed"` and `message` (`400`, `403`, `500`).

The upload page renders a free-text subdirectory input; the entered directory
is appended to the form action as `?subdir=`.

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
./upserver/build.sh     # build fs-upserver image, restart default/fs-upserver and ck-prod/upserver
./downserver/build.sh   # build fs-downserver image, restart private/cksns
./deploy.sh             # apply all manifests
```

Images are built in-cluster via Kaniko (`my-k8s-build-image`) and manifests are
applied with `my-k8s-deploy`. Tacet placeholders in manifests are rendered at
deploy time; secrets such as the `upserverbasicauth` password stay in Vaultwarden.

For local upserver testing:

```bash
cd upserver/code
UPSERVER_PUBLIC_ADDR=127.0.0.1:8080 UPSERVER_UPLOAD_DIR=/tmp/upserver-files SHOW_URL=false UPSERVER_PAGEUP_ENABLED=true UPSERVER_AGENTUP_ENABLED=true UPSERVER_AGENTUP_API_TOKEN=dev-token go run .
```
