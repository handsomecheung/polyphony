# KOCR

A lightweight OCR microservice built with FastAPI, `ocrmypdf`, and `tesseract`. It is designed to act as a low-level base service that abstracts the complex system dependencies required for OCR (such as `tesseract-ocr`, ghostscript, and language packs), allowing client applications/skills to perform OCR via a simple HTTP API.

`POST /ocr` accepts either a PDF document or an image and detects the type from the uploaded bytes; the filename extension is ignored. `POST /ocr/image` remains available as an image-only alias.

It supports two kinds of input:

- **PDF** (`%PDF-` header): text extraction with optional OCR via `ocrmypdf`.
- **Image** (JPEG/PNG/WebP/GIF/BMP/TIFF): direct OCR of a bitmap image via `tesseract`, without converting it to PDF.

Unsupported input types return HTTP `415`.

## API Specification

### GET `/ping`

Health check endpoint.

#### Response

- **Content-Type**: `application/json`
- **Body**:
  ```json
  {
    "ping": "pong"
  }
  ```

### POST `/ocr`

Performs OCR on a PDF document or an image. The type is detected from the uploaded bytes: a `%PDF-` header in the first 1024 bytes selects the PDF path; otherwise the file is treated as an image if Pillow can decode it. The filename extension is not used.

For PDFs, it automatically detects digital text with `pdfplumber`. If any text is found, it returns the digital text without OCR unless `force_ocr`, `redo_ocr`, or `skip_text` is set. `ocrmypdf` is used for the OCR path.

For images, the image is normalized before OCR: EXIF orientation is applied, transparency is flattened onto white, images smaller than 1000 px on their longest side are upscaled 2x, images larger than 3000 px on their longest side are downscaled, and the result is passed to `tesseract`.

#### Request

- **Content-Type**: `multipart/form-data`
- **Body parameters**:
  - `file`: `UploadFile` (Required) - A PDF document or an image (max 30 MiB / 60 megapixels for images).
  - `lang`: `str` (Optional, default `"jpn+eng"`) - OCR language (e.g., `"jpn+eng"`, `"eng"`).
  - `force_ocr`: `bool` (Optional, default `false`) - PDF only. Force OCR on all pages even if text is detected.
  - `redo_ocr`: `bool` (Optional, default `false`) - PDF only. Redo OCR on pages that already contain text.
  - `skip_text`: `bool` (Optional, default `false`) - PDF only. OCR pages that lack text and skip pages that already have it.
  - `psm`: `int` (Optional, default `3`) - Image only. Tesseract page segmentation mode (0-13).

PDF-only parameters are ignored for images, and `psm` is ignored for PDFs.

#### Response

- **Content-Type**: `application/json`
- **Body (PDF)**:
  ```json
  {
    "kind": "pdf",
    "text_base64": "Base64 encoded extracted text content from the PDF",
    "ocr_performed": true,
    "pages": 3,
    "lang": "jpn+eng"
  }
  ```
- **Body (image)**:
  ```json
  {
    "kind": "image",
    "text_base64": "Base64 encoded extracted text content from the image",
    "ocr_performed": true,
    "width": 1190,
    "height": 1683,
    "lang": "jpn+eng"
  }
  ```

Unsupported input returns `415 Unsupported Media Type`. Empty uploads return `400`, images larger than 30 MiB return `413`, and image OCR timeouts return `504`.

### POST `/ocr/image`

Image-only alias for `/ocr`. It accepts the same image parameters and returns the image response shape shown above. A PDF uploaded here is rejected as an unsupported image.

#### Request

- **Content-Type**: `multipart/form-data`
- **Body parameters**:
  - `file`: `UploadFile` (Required) - The image file to be processed (max 30 MiB / 60 megapixels).
  - `lang`: `str` (Optional, default `"jpn+eng"`) - Tesseract language specification.
  - `psm`: `int` (Optional, default `3`) - Tesseract page segmentation mode (0-13).

#### Response

- **Content-Type**: `application/json`
- **Body**:
  ```json
  {
    "kind": "image",
    "text_base64": "Base64 encoded extracted text content from the image",
    "ocr_performed": true,
    "width": 1190,
    "height": 1683,
    "lang": "jpn+eng"
  }
  ```

---

## Configuration

The service is configured via environment variables:

| Variable | Default | Description |
|---|---|---|
| `OMP_THREAD_LIMIT` | `1` | Limits tesseract OpenMP worker threads so the API stays responsive under concurrent OCR. |
| `OCR_CONCURRENCY` | `2` | Maximum number of concurrent OCR subprocesses (PDF and image). |
| `OCR_TIMEOUT_SECONDS` | `100` | Timeout for a single image tesseract run. Keep it below the caller's request timeout. |

---

## Usage Examples

### 1. Using curl (PDF)
```bash
curl -X POST \
  -F "file=@/path/to/document.pdf" \
  -F "skip_text=true" \
  http://ocr-service/ocr > response.json
```

### 2. Using curl (image)
```bash
curl -X POST \
  -F "file=@/path/to/poster.jpg" \
  -F "lang=jpn+eng" \
  http://ocr-service/ocr > response.json
```

`/ocr/image` is still available as an image-only alias.

### 3. Python Integration
```python
import base64
import requests


def run_ocr(pdf_path, url="http://ocr-service/ocr", skip_text=True):
    with open(pdf_path, "rb") as f:
        files = {"file": (pdf_path, f, "application/pdf")}
        response = requests.post(url, files=files, data={"skip_text": str(skip_text).lower()})

    if response.status_code != 200:
        raise Exception(f"OCR failed: {response.text}")

    return base64.b64decode(response.json()["text_base64"]).decode("utf-8")


def run_image_ocr(image_path, url="http://ocr-service/ocr", lang="jpn+eng"):
    with open(image_path, "rb") as f:
        files = {"file": (image_path, f)}
        response = requests.post(url, files=files, data={"lang": lang})

    if response.status_code != 200:
        raise Exception(f"OCR failed: {response.text}")

    return base64.b64decode(response.json()["text_base64"]).decode("utf-8")
```

---

## Development & Deployment

### Build the Image
To build the Docker image in-cluster via Kaniko, run the build script:
```bash
./build.sh
```

### Deploy to Kubernetes
To deploy the service, apply the Kubernetes manifest using the deployment script:
```bash
./deploy.sh
```
This deploys the service in the `default` namespace under the `kocr` deployment.

The deployment runs with one always-on replica because `webreader` calls the service synchronously from inside the cluster. The ingress at `kocr.<domain>` remains available for manual use; the Sablier scale-to-zero middleware is no longer attached to it.
