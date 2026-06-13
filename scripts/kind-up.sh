#!/usr/bin/env bash
# Spin up the whole platform on a local kind cluster: cert-manager, the operator,
# the activator, and the two sample Apps. Idempotent enough to re-run.
#
# Needs: kind, kubectl, docker. No cloud account, no registry — images are built
# locally and loaded straight into the kind nodes.
set -euo pipefail

CLUSTER=plinth
IMG_PREFIX=ghcr.io/asif/plinth
IMG_TAG=0.1.0
CERT_MANAGER_VERSION=v1.16.2

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$here"

step() { printf '\n\033[1;36m==> %s\033[0m\n' "$*"; }

step "Creating kind cluster '$CLUSTER' (if it doesn't exist)"
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  kind create cluster --name "$CLUSTER"
else
  echo "cluster already exists, reusing it"
fi

step "Installing cert-manager $CERT_MANAGER_VERSION (the webhook needs it for certs)"
kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
echo "waiting for cert-manager to come up..."
kubectl -n cert-manager rollout status deploy/cert-manager --timeout=180s
kubectl -n cert-manager rollout status deploy/cert-manager-webhook --timeout=180s
kubectl -n cert-manager rollout status deploy/cert-manager-cainjector --timeout=180s

step "Building images (manager, activator, echo) at $IMG_TAG"
docker build -t "${IMG_PREFIX}-manager:${IMG_TAG}"   --build-arg SERVICE=manager   -f docker/Dockerfile .
docker build -t "${IMG_PREFIX}-activator:${IMG_TAG}" --build-arg SERVICE=activator -f docker/Dockerfile .
docker build -t "${IMG_PREFIX}-echo:${IMG_TAG}"      --build-arg SERVICE=echo      -f docker/Dockerfile .

step "Loading images into the kind node"
kind load docker-image --name "$CLUSTER" \
  "${IMG_PREFIX}-manager:${IMG_TAG}" \
  "${IMG_PREFIX}-activator:${IMG_TAG}" \
  "${IMG_PREFIX}-echo:${IMG_TAG}"

step "Installing the plinth control plane"
kubectl apply -k config/default
echo "waiting for the operator and activator..."
kubectl -n plinth-system rollout status deploy/plinth-manager --timeout=180s
kubectl -n plinth-system rollout status deploy/plinth-activator --timeout=180s

step "Deploying the sample Apps"
kubectl create namespace demo --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f config/samples/app_web.yaml
kubectl apply -f config/samples/app_scaletozero.yaml

step "Done. A few things to try:"
cat <<'EOF'

  # See your Apps and the modes plinth put them in:
  kubectl -n demo get apps

  # The objects plinth built from the 'web' App (you wrote none of these):
  kubectl -n demo get deploy,svc,hpa,pdb,networkpolicy -l app.kubernetes.io/name=web

  # Watch the scale-to-zero service idle down to nothing (give it ~2 min):
  kubectl -n demo get deploy internal-tool -w

  # Then wake it with a single request and watch a pod appear:
  kubectl -n demo run curl --image=curlimages/curl --restart=Never --rm -it -- \
    curl -s http://internal-tool.demo.svc.cluster.local/

EOF
