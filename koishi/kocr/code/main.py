import base64
import io
import logging
import os
import re
import subprocess
import tempfile
import threading

import pdfplumber
from fastapi import FastAPI, File, Form, HTTPException, UploadFile
from PIL import Image, ImageOps

# Cap the decoded pixel count to avoid exhausting memory on hostile uploads.
MAX_IMAGE_PIXELS = 60_000_000
MAX_IMAGE_BYTES = 30 * 1024 * 1024
MAX_IMAGE_DIMENSION = 3000
LANG_PATTERN = re.compile(r"^[A-Za-z0-9_+-]{1,64}$")


def _env_int(name: str, default: int, minimum: int = 1) -> int:
    try:
        value = int(os.getenv(name, str(default)))
    except ValueError:
        return default
    return max(minimum, value)


# OCR is CPU heavy. Limit concurrent subprocesses so a burst of requests does
# not starve the API process or exhaust the container's memory.
OCR_CONCURRENCY = _env_int("OCR_CONCURRENCY", 2)
OCR_TIMEOUT_SECONDS = _env_int("OCR_TIMEOUT_SECONDS", 100)
OCR_SEMAPHORE = threading.BoundedSemaphore(OCR_CONCURRENCY)

Image.MAX_IMAGE_PIXELS = MAX_IMAGE_PIXELS


class EndpointFilter(logging.Filter):
    def filter(self, record: logging.LogRecord) -> bool:
        return record.getMessage().find("/ping") == -1


logging.getLogger("uvicorn.access").addFilter(EndpointFilter())

logging.basicConfig(level=logging.INFO)
logger = logging.getLogger("kocr")

app = FastAPI(title="KOCR API")


@app.get("/ping")
async def ping():
    return {"ping": "pong"}


def _read_upload(file: UploadFile) -> bytes:
    try:
        contents = file.file.read()
    except Exception as e:
        logger.error(f"Failed to read uploaded file: {e}")
        raise HTTPException(status_code=500, detail=f"Failed to read upload: {str(e)}")
    if not contents:
        raise HTTPException(status_code=400, detail="Uploaded file is empty.")
    return contents


def _detect_kind(contents: bytes) -> str:
    """Return "pdf", "image", or "unknown" based on the uploaded bytes."""
    if b"%PDF-" in contents[:1024]:
        return "pdf"
    try:
        with Image.open(io.BytesIO(contents)):
            return "image"
    except Image.DecompressionBombError:
        # Let the image path return the size-specific error.
        return "image"
    except Exception:
        return "unknown"


def _ocr_pdf(
    contents: bytes,
    lang: str,
    force_ocr: bool,
    redo_ocr: bool,
    skip_text: bool,
) -> dict:
    if not LANG_PATTERN.match(lang):
        raise HTTPException(status_code=400, detail="Invalid OCR language specification.")

    with tempfile.TemporaryDirectory() as tmpdir:
        input_path = os.path.join(tmpdir, "input.pdf")
        output_path = os.path.join(tmpdir, "output.pdf")
        sidecar_path = os.path.join(tmpdir, "output.txt")

        try:
            with open(input_path, "wb") as f:
                f.write(contents)
        except Exception as e:
            logger.error(f"Failed to save uploaded file: {e}")
            raise HTTPException(status_code=500, detail=f"Failed to save upload: {str(e)}")

        # Check if the PDF already contains text using pdfplumber.
        has_text = False
        digital_text = ""
        page_count = 0
        try:
            with pdfplumber.open(input_path) as pdf:
                page_count = len(pdf.pages)
                for page in pdf.pages:
                    page_text = page.extract_text()
                    if page_text:
                        digital_text += page_text + "\n"
            if digital_text.strip():
                has_text = True
        except Exception as e:
            logger.error(f"Failed to extract text with pdfplumber: {e}")

        # skip_text still needs ocrmypdf to run: it OCRs the pages that lack
        # text and skips the ones that already have it.
        run_ocr = force_ocr or redo_ocr or skip_text or not has_text

        if not run_ocr:
            logger.info("PDF already contains text. Skipping OCR.")
            text_base64 = base64.b64encode(digital_text.encode("utf-8")).decode("utf-8")

            return {
                "kind": "pdf",
                "text_base64": text_base64,
                "ocr_performed": False,
                "pages": page_count,
                "lang": lang,
            }

        cmd = ["ocrmypdf", "-l", lang, "--sidecar", sidecar_path]
        if force_ocr:
            cmd.append("--force-ocr")
        if redo_ocr:
            cmd.append("--redo-ocr")
        if skip_text:
            cmd.append("--skip-text")

        cmd.extend([input_path, output_path])

        logger.info(f"Running command: {' '.join(cmd)}")
        try:
            with OCR_SEMAPHORE:
                subprocess.run(
                    cmd,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    text=True,
                    encoding="utf-8",
                    errors="replace",
                    check=True,
                )
            logger.info("OCR completed successfully")
        except subprocess.CalledProcessError as e:
            logger.error(f"ocrmypdf failed with code {e.returncode}")
            logger.error(f"stdout: {e.stdout}")
            logger.error(f"stderr: {e.stderr}")
            raise HTTPException(
                status_code=500,
                detail=f"OCR execution failed: {e.stderr or e.stdout}",
            )

        extracted_text = ""
        if os.path.exists(sidecar_path):
            try:
                with open(sidecar_path, "r", encoding="utf-8") as f:
                    extracted_text = f.read()
            except Exception as e:
                logger.error(f"Failed to read sidecar text file: {e}")

        text_base64 = base64.b64encode(extracted_text.encode("utf-8")).decode("utf-8")

        return {
            "kind": "pdf",
            "text_base64": text_base64,
            "ocr_performed": True,
            "pages": page_count,
            "lang": lang,
        }


def _ocr_image(contents: bytes, lang: str, psm: int) -> dict:
    if not LANG_PATTERN.match(lang):
        raise HTTPException(status_code=400, detail="Invalid OCR language specification.")
    if psm < 0 or psm > 13:
        raise HTTPException(status_code=400, detail="psm must be between 0 and 13.")
    if len(contents) > MAX_IMAGE_BYTES:
        raise HTTPException(
            status_code=413,
            detail=f"Image exceeds the {MAX_IMAGE_BYTES} byte limit.",
        )

    # Hold the slot across decode and tesseract so at most OCR_CONCURRENCY
    # images are decoded into memory at once.
    with OCR_SEMAPHORE:
        with tempfile.TemporaryDirectory() as tmpdir:
            input_path = os.path.join(tmpdir, "page.png")

            # Normalize the image: apply EXIF orientation, flatten transparency onto
            # white, and upscale small images so tesseract has enough pixels to work with.
            try:
                with Image.open(io.BytesIO(contents)) as source:
                    if source.width * source.height > MAX_IMAGE_PIXELS:
                        raise HTTPException(
                            status_code=413,
                            detail=f"Image exceeds the {MAX_IMAGE_PIXELS} pixel limit.",
                        )
                    source.load()
                    image = ImageOps.exif_transpose(source)
                    if image.mode in ("RGBA", "LA", "P"):
                        rgba = image.convert("RGBA")
                        background = Image.new("RGB", rgba.size, (255, 255, 255))
                        background.paste(rgba, mask=rgba.split()[-1])
                        image = background
                    else:
                        image = image.convert("RGB")
                    width, height = image.size
                    if max(width, height) < 1000:
                        image = image.resize((width * 2, height * 2), Image.LANCZOS)
                    elif max(width, height) > MAX_IMAGE_DIMENSION:
                        scale = MAX_IMAGE_DIMENSION / max(width, height)
                        image = image.resize(
                            (max(1, int(width * scale)), max(1, int(height * scale))),
                            Image.LANCZOS,
                        )
                    image.save(input_path, "PNG")
            except HTTPException:
                raise
            except Exception as e:
                logger.error(f"Failed to decode uploaded image: {e}")
                raise HTTPException(status_code=400, detail=f"Unsupported image file: {str(e)}")

            cmd = [
                "tesseract",
                input_path,
                "stdout",
                "-l",
                lang,
                "--psm",
                str(psm),
                "-c",
                "preserve_interword_spaces=1",
            ]
            logger.info(f"Running command: {' '.join(cmd)}")
            try:
                result = subprocess.run(
                    cmd,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    text=True,
                    encoding="utf-8",
                    errors="replace",
                    check=True,
                    timeout=OCR_TIMEOUT_SECONDS,
                )
            except subprocess.TimeoutExpired:
                logger.error("tesseract timed out")
                raise HTTPException(status_code=504, detail="OCR execution timed out.")
            except subprocess.CalledProcessError as e:
                logger.error(f"tesseract failed with code {e.returncode}")
                logger.error(f"stderr: {e.stderr}")
                raise HTTPException(
                    status_code=500,
                    detail=f"OCR execution failed: {e.stderr or e.stdout}",
                )

            text_base64 = base64.b64encode(result.stdout.encode("utf-8")).decode("utf-8")

            return {
                "kind": "image",
                "text_base64": text_base64,
                "ocr_performed": True,
                "width": width,
                "height": height,
                "lang": lang,
            }


@app.post("/ocr")
def perform_ocr(
    file: UploadFile = File(...),
    lang: str = Form("jpn+eng"),
    force_ocr: bool = Form(False),
    redo_ocr: bool = Form(False),
    skip_text: bool = Form(False),
    psm: int = Form(3),
):
    """OCR a PDF or an image; the type is detected from the uploaded bytes."""
    contents = _read_upload(file)
    kind = _detect_kind(contents)
    if kind == "pdf":
        return _ocr_pdf(contents, lang, force_ocr, redo_ocr, skip_text)
    if kind == "image":
        return _ocr_image(contents, lang, psm)
    raise HTTPException(
        status_code=415,
        detail="Unsupported file type. Expected a PDF document or an image.",
    )


@app.post("/ocr/image")
def perform_image_ocr(
    file: UploadFile = File(...),
    lang: str = Form("jpn+eng"),
    psm: int = Form(3),
):
    """OCR a single image; kept as an image-only alias for /ocr."""
    contents = _read_upload(file)
    return _ocr_image(contents, lang, psm)
