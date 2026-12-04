#!/bin/bash
set -e

cd "$(dirname "${BASH_SOURCE[0]}")"

my-k8s-deploy --file=k8s.namespace.yaml
my-k8s-deploy --file=k8s.networkpolicy.yaml

my-k8s-deploy --file=k8s.app.portwarden.yaml
my-k8s-deploy --file=k8s.app.vaultwarden.yaml
