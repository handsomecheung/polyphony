#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"

manifest=$(mktemp --suffix=.yaml)
trap 'rm -- "$manifest"' EXIT
awk '
    $0 == "    # Filled from config.json by deploy.sh." {
        while ((getline line < "config.json") > 0) print "    " line
        close("config.json")
        next
    }
    { print }
' k8s.app.yaml > "$manifest"
my-k8s-deploy --file="$manifest"
