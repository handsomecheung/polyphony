#!/usr/bin/env bash
set -e

cd "$(dirname "${BASH_SOURCE[0]}")"

tacet-wrapper run --env-file env -- python3.12 main.py
