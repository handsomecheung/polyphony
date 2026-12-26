#!/bin/bash
set -e

cd "$(dirname "${BASH_SOURCE[0]}")"
my-k8s-build-image "cloudpublic/default/fs-upserver:latest"
kubectl -n default rollout restart deployment fs-upserver
kubectl -n default rollout restart deployment fs-upserver-cksns
