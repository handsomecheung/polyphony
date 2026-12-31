#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"

chart=$(mktemp -d)
trap 'rm -rf "$chart"' EXIT
curl -fsSL -o "$chart/juicefs-csi.tgz" \
    https://github.com/juicedata/charts/releases/download/helm-chart-juicefs-csi-driver-0.34.0/juicefs-csi-driver-0.34.0.tgz
echo "b62f8a290f9cf98286c3fc1e2e7c66b0501f26411eef7ad8521a91565bd3eb30  $chart/juicefs-csi.tgz" | sha256sum -c -

if [[ -f "${HOME}/.kube/get-token.devbox-user.sh" ]]; then
    bash "${HOME}/.kube/get-token.devbox-user.sh" session >/dev/null
fi

# Replace the query supplied by Aiven with the TLS and pool settings in the template.
tacet-wrapper inject -i k8s.secret.yaml \
    | sed -E '/^  metaurl: /s/\?[^"]*(\?sslmode=verify-full)/\1/' \
    | kubectl apply -f -

helm upgrade --install juicefs-csi "$chart/juicefs-csi.tgz" \
    --namespace juicefs-system \
    --values k8s.values.yaml --wait --timeout 5m

job=$(kubectl -n juicefs-system create -f k8s.format.yaml -o name)
echo "Waiting for $job"
if ! kubectl -n juicefs-system wait --for=condition=complete --timeout=330s "$job"; then
    kubectl -n juicefs-system describe "$job"
    exit 1
fi

my-k8s-deploy --file=k8s.volume.ckprod-common.yaml
kubectl -n ck-prod wait --for=jsonpath='{.status.phase}'=Bound pvc/ckprod-common --timeout=120s

my-k8s-deploy --file=k8s.volume.juicefs-files.yaml
kubectl -n default wait --for=jsonpath='{.status.phase}'=Bound pvc/juicefs-files --timeout=120s
../../media/openlist/deploy.sh
