#!/usr/bin/env bash
set -ex

cd "$(dirname "${BASH_SOURCE[0]}")/test/static"

OUTPUT_DIR=$(pwd)/..

# Test files:
# - test-pdfs.*.pdf
# - test-images.*.jpg from:
#   - https://www.bpo.tokyo/... (event poster)
#   - https://kyudo-kaikan.org/event.html (five flyer images behind the detail links)

shopt -s nullglob
files=(test-pdfs.*.pdf test-images.*.jpg)
if (( ${#files[@]} == 0 )); then
    echo "No test files found in $(pwd)" >&2
    exit 1
fi

DOMAIN="https://kocr.home4p.{{ tacet://org/Default/DevOps/Base/infra-domains/x }}"
: > "${OUTPUT_DIR}/test-files.result.text.txt"

for file in "${files[@]}"; do
    echo "test file: ${file}"

    DOMAIN="$DOMAIN" tacet-wrapper run -- bash -c "curl -f -X POST -F 'file=@${file}' -F 'lang=jpn+eng' \"\${DOMAIN}/ocr\"" > "${OUTPUT_DIR}/${file}.result.json"
    jq -r .text_base64 "${OUTPUT_DIR}/${file}.result.json" | base64 -d > "${OUTPUT_DIR}/${file}.result.text.txt"
    {
        echo "===== ${file} ====="
        cat "${OUTPUT_DIR}/${file}.result.text.txt"
        echo
    } >> "${OUTPUT_DIR}/test-files.result.text.txt"
done
