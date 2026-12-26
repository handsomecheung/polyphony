#!/bin/bash
set -e

cd "$(dirname "${BASH_SOURCE[0]}")"

bash ./downserver/deploy.sh
bash ./upserver/deploy.sh
