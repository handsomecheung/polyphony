# webreader

`webreader` is an in-cluster HTTP proxy and abstraction service that fetches web pages and converts them into clean, structured Markdown for other services (such as RAG pipelines, AI agents, and indexing tools) across the `koishi` cluster.

## Architecture

`webreader` abstracts the underlying extraction/scraping backend behind a uniform Go `Provider` interface.

```
Caller (gen / prag / etc.)
        │
        ▼
   [ webreader ] ─── (Provider Interface)
                            │
            ┌───────────────┼────────────────┐
            ▼               ▼                ▼
     Jina Reader        Firecrawl       Direct HTTP
    (r.jina.ai)     (api.firecrawl.dev)  (in-container)
                                             │
                                             ├─ (optional, ocr=kocr) ──────▶ kocr
                                             │                          (tesseract image OCR)
                                             └─ (optional, ocr=arondo) ──▶ arondo-cli
                                                                        (LLM vision OCR via Arondo)
```

This ensures callers never depend directly on specific third-party APIs or authentication details. When backend implementations are changed or extended (e.g., adding Firecrawl or a self-hosted crawler), caller code remains untouched.

`webreader` can also delegate image OCR to the in-cluster [`kocr`](../kocr) service. This is opt-in per request (`ocr: "kocr"` in `static.direct` mode) and keeps the heavy OCR dependencies out of the Go image.

---

## API Reference

### 1. Fetch Markdown

#### POST `/v1/markdown`
Fetch a webpage and return a JSON payload containing structured Markdown and metadata.

**Request Body (JSON):**
- `url` (required, string): Target webpage URL to read.
- `mode` (optional, string): Fetch mode — controls how the page is retrieved.
  - `"static"` (default): Fetches raw HTML without JavaScript rendering (via Jina Reader).
  - `"static.direct"`: Fetches HTML directly from the container and converts it locally to Markdown. Does not execute JavaScript or call Jina/Firecrawl. Uses the container's network egress and ignores `HTTP_PROXY`/`HTTPS_PROXY` environment variables.
  - `"rendered"`: Fetches the page after full JavaScript execution, e.g. for SPAs (via Firecrawl).
- `language` (optional, string): Language / locale preference (e.g. `zh-CN`, `ja`, `en`), defaults to `DEFAULT_LANGUAGE`.
- `remove_media` (optional, string): Media filter mode — `"on"` removes image URLs, video, audio, embedded media, and other non-text media while preserving image alternative text (for example, a pagination link label); `"off"` (default) preserves them.
- `ocr` (optional, string): Image OCR mode — `"kocr"` recognizes text in page images with kocr (tesseract); `"arondo"` does the same with an LLM through Arondo (see "LLM OCR via Arondo" below), which is much slower but far more accurate; both insert the recognized text into the Markdown after the source image or image link's block-level container; `"off"` (default) leaves images untouched. A URL that points directly at an image is also supported: with `"kocr"` or `"arondo"` the image is OCR-ed and returned with a `**OCR**` block, and with `"off"` it is returned as a Markdown image link. Only supported with `mode: "static.direct"`, and only when the server has `KOCR_URL` configured (`"kocr"`) or Arondo configured (`"arondo"`). Pages whose content is entirely inside posters or flyer images become searchable with this option. Because OCR is CPU heavy, OCR requests use at least `OCR_MIN_TIMEOUT_SECONDS` (default 120) even when a smaller `timeout_seconds` is supplied.
- `timeout_seconds` (optional, integer): Timeout override for the request.
- `cache` (optional, string): `"on"` reads from cache and writes fresh results; `"off"` bypasses cache reads and does not write results; `"refresh"` bypasses the current entry and overwrites it with the fresh result; when omitted, cached results may be read but fresh results are not written.
- `custom_headers` (optional, object): Additional HTTP headers to forward to the target/provider.
- `actions` (optional, array of objects): Browser interaction steps to execute before content extraction (supported when `mode: "rendered"`). Includes actions like `click`, `write`, `wait`, `executeJavascript`, etc. Different action sequences generate distinct cache keys.

Requests with `custom_headers` bypass cache reads and writes, preventing a response derived from credentials or user-specific headers from being shared.

**Example Request:**
```bash
curl -X POST "http://webreader/v1/markdown" \
  -H "Content-Type: application/json" \
  -d '{
    "url": "https://en.wikipedia.org/wiki/Kubernetes",
    "mode": "static",
    "timeout_seconds": 30
  }'
```

**Example Request (direct from the container):**
```bash
curl -X POST "http://webreader/v1/markdown" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://www.tpo.or.jp/concert/?category=all","mode":"static.direct","cache":"off"}'
```

`static.direct` mode supports `language`, `custom_headers`, `remove_media`, `ocr`, timeouts, and the existing cache options, with cache entries separated by mode. It returns the final URL after redirects, the page title and description, and Markdown with absolute links. It preserves page structure rather than applying article-only extraction. HTML/XHTML, plain text, and images are supported; other content types and responses larger than 10 MiB are rejected. Browser `actions` are rejected in `static.direct` mode. The default User-Agent across all modes (`static`, `static.direct`, and `rendered`) is `Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36`; override it with `custom_headers: {"User-Agent": "..."}`.

When `ocr: "kocr"` (or `"arondo"`) is used, images referenced by `<img>` and links pointing directly at image files (for example a `詳細` link to a JPEG flyer) are fetched and sent to kocr. Images inside `header`, `nav`, `footer`, or `aside` are ignored, as are images smaller than `OCR_MIN_IMAGE_DIMENSION` and SVG/GIF files. At most `OCR_MAX_IMAGES` images are processed per page, in document order. Relative `srcset` candidates are resolved against the page URL, and the largest `w` candidate (or the highest `x` candidate when no `w` descriptor is present) is preferred. Recognized text is inserted as a `**OCR**` block after the source image/link's nearest block-level container; table cells and list items receive it inline after a `<br>`. The response `metadata.ocr` object reports `images`, `texts`, `empty`, `skipped`, `failed`, and `duration_ms`. Per-image OCR failures are logged and skipped; if the overall request deadline expires, the request fails. OCR mode is part of the cache key, so OCR and non-OCR results are cached separately.

A URL that points directly at an image is returned as a Markdown image link. With OCR enabled, the image is downloaded once and sent to kocr, and the recognized text is appended as a `**OCR**` block. With `ocr: "off"`, only the image link is returned. `remove_media: "on"` removes the image link but keeps OCR text. SVG and GIF images are not sent to OCR. If OCR fails or produces no text, the image link is returned and `metadata.ocr` records `failed` or `empty`. The `OCR_MIN_IMAGE_DIMENSION` filter applies to images discovered in a page; a directly requested image URL is not filtered by that dimension threshold.

`static.direct` also decodes pages that declare no charset at all: if the response is not valid UTF-8, it tries Shift_JIS and EUC-JP and uses the decoding that looks like Japanese text.

**Example Request (OCR a page whose content is inside images):**
```bash
curl -X POST "http://webreader/v1/markdown" \
  -H "Content-Type: application/json" \
  -d '{
    "url": "https://kyudo-kaikan.org/event.html",
    "mode": "static.direct",
    "ocr": "kocr",
    "timeout_seconds": 120
  }'
```

**Example Request (OCR a direct image URL):**
```bash
curl -X POST "http://webreader/v1/markdown" \
  -H "Content-Type: application/json" \
  -d '{
    "url": "https://kyudo-kaikan.org/event_img/zenbach_2026.jpg",
    "mode": "static.direct",
    "ocr": "kocr",
    "timeout_seconds": 120
  }'
```

**Example Request (JS-rendered page with browser actions):**
```bash
curl -X POST "http://webreader/v1/markdown" \
  -H "Content-Type: application/json" \
  -d '{
    "url": "https://example.com/search-page",
    "mode": "rendered",
    "actions": [
      {
        "type": "executeJavascript",
        "script": "document.querySelector(\"#search\").value = \"query\"; document.querySelector(\"#form\").submit();"
      },
      {
        "type": "wait",
        "milliseconds": 3000
      }
    ]
  }'
```

**Example JSON Response:**
```json
{
  "url": "https://en.wikipedia.org/wiki/Kubernetes",
  "title": "Kubernetes - Wikipedia",
  "description": "An open-source container orchestration system...",
  "content": "# Kubernetes\n\nKubernetes is an open-source container orchestration system...",
  "provider": "jina",
  "status_code": 200,
  "metadata": {
    "duration_ms": 612,
    "usage": {
      "tokens": 1420
    }
  }
}
```

---

### 2. Service Health & Status

#### GET `/health`
Returns `{"status": "ok"}` for Kubernetes liveness/readiness probes.

#### GET `/v1/status`
Returns metrics about the current worker pool queue and rate limiting state.

**Example Response:**
```json
{
  "static.direct": {
    "max_concurrent": 1,
    "requests_per_minute": 60,
    "active_requests": 0,
    "waiting_requests": 0
  },
  "static": {
    "max_concurrent": 1,
    "requests_per_minute": 60,
    "active_requests": 0,
    "waiting_requests": 0
  },
  "rendered": {
    "max_concurrent": 1,
    "requests_per_minute": 60,
    "active_requests": 0,
    "waiting_requests": 0
  }
}
```

#### GET `/v1/providers`
Lists registered reader providers and the default provider.

**Example Response:**
```json
{
  "default": "jina",
  "providers": [
    "jina"
  ]
}
```

### 3. Dashboard

#### GET `/dashboard`
Displays a small, auto-refreshing operational dashboard for the current process. It shows worker-pool metrics, requests waiting for a worker or rate-limit slot, and the most recent requests. Each request includes its URL and submitted parameters. The cached response is expandable when that result was successfully stored in Redis (or served from Redis).

#### GET `/v1/dashboard`
Returns the same dashboard state as JSON for programmatic use.

Dashboard history is retained in process memory only and is reset whenever the service restarts. Its size is bounded by `DASHBOARD_HISTORY_LIMIT`.

### LLM OCR via Arondo (`ocr: "arondo"`)

kocr (tesseract) struggles with stylised posters and Japanese layouts. With `ocr: "arondo"` each image that would be sent to kocr is instead delegated to an LLM agent through [`arondo-cli`](https://github.com/handsomecheung/Arondo):

```
arondo-cli send --automation --once --cache on --agent <ARONDO_OCR_AGENT> \
  --attach <image> --output json --timeout <remaining request time> "<transcribe the image ...>"
```

- Image selection, size limits, insertion format, `metadata.ocr` and error handling are identical to `ocr: "kocr"`; only the recognizer differs. Cache entries are separate for `off`, `kocr` and `arondo`.
- The agent is asked to read the image with its own vision (not tesseract) and reply with the transcription between `<ocr_text>` and `</ocr_text>`; webreader extracts that block from the CLI's `rawOutput`. A reply without those tags counts as a failed image.
- Each image creates a hidden, single-use automation session on the selected Runner, so it takes roughly 15–60 s and consumes agent quota. At most `OCR_MAX_IMAGES` images are processed per page, two at a time; pass a larger `timeout_seconds` (capped by `MAX_TIMEOUT_SECONDS`) for image-heavy pages.
- The `OCR_LANGUAGES` setting is a tesseract hint and is ignored by this engine.
- The feature is enabled only when `ARONDO_SERVER`, `ARONDO_CLIENT_TOKEN` and the CLI binary are all present; otherwise `ocr: "arondo"` returns HTTP 400. The deployment reads the token from the Vaultwarden item `arondo-tokens/cli-devbox`.

---

## Configuration

The service is configured via environment variables:

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8080` | Port for the HTTP server to listen on |
| `DEFAULT_LANGUAGE` | *(required)* | Default language/locale preference (e.g. `zh-CN`, `ja`, `en`). Service fails to start if not set. |
| `JINA_API_KEY` | `""` | Optional API key for Jina Reader authentication |
| `FIRECRAWL_APIKEY` | `""` | API key for Firecrawl (required when `mode: "rendered"` is used) |
| `REDIS_URL` | *(required)* | Redis connection URL, e.g. `redis://:PASSWORD@redis.ck-dev:6379` |
| `REDIS_CACHE_TTL_SECONDS` | *(required)* | Positive cache expiration in seconds; service fails to start if absent or invalid |
| `CACHE_KEY_PREFIX` | `webreader` | Prefix applied to every Redis cache key (the deployment uses `webreader:markdown:v3:`) |
| `DEFAULT_TIMEOUT_SECONDS` | `45` | Default request timeout in seconds |
| `MAX_TIMEOUT_SECONDS` | `600` | Maximum allowed request timeout in seconds |
| `MAX_CONCURRENT_REQUESTS` | `1` | Parallel concurrency limit for each mode's worker pool (default: 1 = serialized per mode) |
| `MAX_STATICDIRECT_REQUESTS_PER_MINUTE` | `60` | Maximum static.direct-mode outbound requests in any rolling 1-minute window |
| `MAX_STATIC_REQUESTS_PER_MINUTE` | `60` | Maximum static-mode outbound requests in any rolling 1-minute window (0 = disabled) |
| `MAX_RENDERED_REQUESTS_PER_MINUTE` | `60` | Maximum rendered-mode outbound requests in any rolling 1-minute window (0 = disabled) |
| `KOCR_URL` | `""` | Base URL of the kocr service (for example `http://kocr`). When empty, requests with `ocr: "kocr"` are rejected |
| `OCR_LANGUAGES` | `jpn+eng` | Tesseract language specification sent to kocr |
| `OCR_MAX_IMAGES` | `8` | Maximum number of images OCR-ed per page |
| `OCR_MIN_IMAGE_DIMENSION` | `200` | Images discovered in a page whose largest dimension is below this are skipped |
| `OCR_MAX_IMAGE_BYTES` | `8388608` | Maximum size of a single image downloaded for OCR |
| `OCR_MIN_TIMEOUT_SECONDS` | `400` | Minimum request timeout applied to OCR requests (`ocr: "kocr"` or `"arondo"`; still capped by `MAX_TIMEOUT_SECONDS`) |
| `ARONDO_SERVER` | `""` | Arondo server base URL. Together with `ARONDO_CLIENT_TOKEN` and the `arondo-cli` binary it enables `ocr: "arondo"` |
| `ARONDO_CLIENT_TOKEN` | `""` | Arondo client access token (passed to the CLI through its environment, never on the command line) |
| `ARONDO_CLI_PATH` | `arondo-cli` | arondo-cli executable name or path (the Docker image installs it in `/usr/local/bin`) |
| `ARONDO_OCR_RUNNER_NAME` | `""` | Optional name of the Arondo Runner that receives the images; when unset (along with `ARONDO_OCR_RUNNER_ID`), any connected Runner can be used |
| `ARONDO_OCR_RUNNER_ID` | `""` | Runner ID; takes precedence over `ARONDO_OCR_RUNNER_NAME` |
| `ARONDO_OCR_AGENT` | `auto` | Value of `arondo-cli send --agent` (`auto`, `claude`, `codex`, `antigravity`, ...) |
| `DASHBOARD_HISTORY_LIMIT` | `20` | Number of recent requests retained in the in-memory dashboard history |

---

## Build & Deployment

### Build Container Image
Build the container image using the cluster's Kaniko build pipeline:
```bash
./build.sh
```

### Deploy to Kubernetes
Deploy the service, deployment, and ingress manifests:
```bash
./deploy.sh
```
