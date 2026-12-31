# fs — Agent Context

Component-specific guidance for agents working in `koishi/fs`. Read the
[root project context](../../AGENTS-CONTEXT.md) and [README.md](README.md) first.

## Scope

The folder contains two Go applications and their Kubernetes definitions:

- `upserver/` — Go upload server (`code/main.go`, `code/main_test.go`,
  `code/go.mod`, embedded `code/templates/upload.html`,
  `code/templates/agent_docs.html`, and `code/static/default.css`, scratch
  Dockerfile).
- `downserver/` — Go static file server (`main.go`, scratch Dockerfile).
- `upserver/k8s.app*.yaml` and `downserver/k8s.app*.yaml` — manifests for five
  workloads (`default/fs-upserver`, `ck-prod/upserver`, `fs-downserver`,
  `fs-downserver-cksns`, `fs-downserver-private`).
- `deploy.sh`, `upserver/deploy.sh`, `downserver/deploy.sh`, `upserver/build.sh`,
  `downserver/build.sh` — deployment and build helpers.

## Rules

- Do not modify code or manifests unless explicitly asked; explain proposed
  changes and their trade-offs first.
- Shell scripts use `#!/usr/bin/env bash`. Keep code comments in English.
- Never hardcode domains, credentials, or secrets in manifests. Use existing
  `{{ tacet://... }}` references and the `upserverbasicauth` Secret pattern.
- Do not change the `hostPath` mounts or `DOWNSERVER_DIR_ROOT` values casually:
  they define what is exposed publicly. In particular `fs-downserver` roots at
  `/data/default` (only the default upload directory), while
  `fs-downserver-cksns` roots at `/data`, exposing `/cksns` as the top-level
  directory.
- `ck-prod/upserver` (`upserver/k8s.app.ckprod.yaml`) uses PVC `ckprod-common`
  (`subPath: warehouse/upserver` mounted at `/files`) and sets `ROOT_URL` to
  `https://downserver.<domainc>`.
- Uploads to the root directory and any non-escaping subdirectory are allowed.
- Keep the health endpoints intact: `/ok` for upserver probes and `/ping` for
  downserver probes.

## upserver implementation notes

- Both applications are plain Go standard-library binaries; do not add
  third-party dependencies without a reason.
- Templates and static assets are compiled into `upserver` with `go:embed`.
  Changing `templates/*.html` or `static/*` requires rebuilding the image.
- Uploads are streamed through `multipart.Reader` directly to disk; avoid
  `ParseMultipartForm` (memory/temp-file usage breaks under the scratch image
  and large uploads).
- Keep the upload validation semantics: `..` segments rejected, filenames
  sanitized before writing, and target paths verified to remain inside
  `UPSERVER_UPLOAD_DIR`.
- `POST /agent/api/v1/files` must stay Bearer-token authenticated with
  constant-time comparison, accept multiple `file` parts in one request, and
  omit the `urls` field from responses even when `SHOW_URL=true`.
  Timestamp prefixing (Tokyo local JST, UTC+9 `YYYYMMDD-HHMMSS_`) is controlled
  by the `?prefix_timestamp=true|false` query parameter and defaults to `false`.
  `GET /agent/docs` serves HTML documentation for all APIs under `/agent/api/`.
  `UPSERVER_PAGEUP_ENABLED` (true/false) is required at startup with no default;
  when false, `GET /` and `POST /` return 404.
  `UPSERVER_AGENTUP_ENABLED` (true/false) is required at startup with no
  default; `UPSERVER_AGENTUP_API_TOKEN` is required non-empty only when enabled
  is true. Both agent routes are registered only when enabled is true. Both
  `default/fs-upserver` and `ck-prod/upserver` enable them. Their dedicated
  upload-api `Ingress` resources (`fs-upserver-upload-api` on `p.<domainx>` and
  `upserver-upload-api` on `upserver.<domainc>`) route `/agent/`, bypass browser
  Basic Auth/SSO, and rely on the app-level token for API calls, the IP filter,
  and the size limit. Read tokens from Vaultwarden via
  `{{ tacet://org/Default/DevOps/Koishi/upserver.agent-upload-api/token }}` and
  `{{ tacet://org/Default/DevOps/Koishi/CK/Prod/upserver-ckprod.agent-upload-api/token }}`.
- Both Dockerfiles build with `CGO_ENABLED=0` and produce scratch images. Any
  new runtime files (CA certs, assets) must be copied into the final stage or
  embedded.

## Deployment behavior

- `fs-upserver` runs one replica backed by the `juicefs-files` PVC
  (`warehouse/upserver/default` subPath mounted at `/files`).
- Both upserver deployments run as UID/GID 1000 and listen on container port
  8080; Services expose port 80. Their `fix-permissions` init container chowns
  `/files` to `1000:1000` before the app starts so uploads are written as
  non-root. Keep the Dockerfile `USER 1000:1000` and manifest `securityContext`
  consistent, and use a port above 1024.
- `fs-upserver` is protected by Basic Auth (`upserverbasicauth` middleware) and a
  2 GB Traefik request body buffer (`fsupserversizelimit`). `ck-prod/upserver`
  uses `sso-domainc` on its main ingress and bypasses SSO on `/agent/` via
  `upserver-upload-api`.
- `fs-downserver` and `fs-downserver-private` disable listing;
  `fs-downserver-cksns` enables it. Do not enable listing on public ingress
  hosts without explicit approval.
- The `build.sh` scripts build the image and restart specific deployments; if you
  add a manifest or deployment, update the relevant `build.sh` restart list and
  the component `deploy.sh`.

## Common tasks

```bash
# Build images and roll out
./upserver/build.sh
./downserver/build.sh

# Apply all manifests
./deploy.sh

# Validate and test locally
cd upserver/code && go vet ./... && go test ./... && go build .
cd downserver && go vet main.go && go build main.go

# Run upserver locally
cd upserver/code
UPSERVER_PUBLIC_ADDR=127.0.0.1:8080 UPSERVER_UPLOAD_DIR=/tmp/upserver-files SHOW_URL=false UPSERVER_PAGEUP_ENABLED=true UPSERVER_AGENTUP_ENABLED=false go run .
```

When testing `upserver`, set `UPSERVER_UPLOAD_DIR` to a writable temporary path
unless you are able to write to `/files`.
