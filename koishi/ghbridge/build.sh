#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"

# The cluster builder uploads its whole working directory before applying .dockerignore.
build_context=$(mktemp -d)
trap 'rm -rf -- "$build_context"' EXIT
mkdir "$build_context/code"
cp Dockerfile .dockerignore "$build_context/"
cp code/{go.mod,go.sum,api.go,config.go,github.go,labels.go,main.go,status.go,openapi.json,docs.html,redoc.html,ISSUE-LABEL-WORKFLOW.md} "$build_context/code/"
cd "$build_context"

my-k8s-build-image "cloudpublic/default/ghbridge:latest" default ghbridge
