#!/usr/bin/env bash
# Deploy the operator to the current `oc` cluster without a registry: the image is
# built on-cluster from this working tree (a binary build), then the Deployment is
# pointed at that ImageStream.
#
# Prerequisites, all of which the script checks and reports rather than failing
# deep inside a reconcile:
#   - the NestedEnvironment CRD is applied (this script does that)
#   - a vsphere-capacity-manager Lease exists in $NAMESPACE
#   - a Secret named $SECRET exists in $NAMESPACE with keys username and password
#
# Usage: hack/deploy-local.sh [namespace] [secret-name]
set -euo pipefail

NAMESPACE="${1:-vsphere-infra-helpers}"
SECRET="${2:-nested-vcenter}"
BUILD_NAME="nested-provisioner"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

say() { printf '\n==> %s\n' "$*"; }
die() { printf '\nERROR: %s\n' "$*" >&2; exit 1; }

command -v oc >/dev/null || die "oc is not on PATH"

say "cluster"
oc whoami >/dev/null || die "not logged in; export KUBECONFIG first"
printf '  user:    %s\n' "$(oc whoami)"
printf '  server:  %s\n' "$(oc whoami --show-server)"
printf '  version: %s\n' "$(oc version -o json 2>/dev/null | sed -n 's/.*"gitVersion": "\([^"]*\)".*/\1/p' | head -1)"

say "CRD"
oc apply -f "${REPO_ROOT}/config/crd/bases/nested.openshift.io_nestedenvironments.yaml"

say "namespace ${NAMESPACE}"
oc get namespace "${NAMESPACE}" >/dev/null 2>&1 || oc create namespace "${NAMESPACE}"

say "build the image on-cluster from ${REPO_ROOT}"
# A binary build sends the working tree, so no registry credentials are needed.
if ! oc get bc "${BUILD_NAME}" -n "${NAMESPACE}" >/dev/null 2>&1; then
  oc new-build --name="${BUILD_NAME}" --binary --strategy=docker \
    --to="${BUILD_NAME}:latest" -n "${NAMESPACE}"
fi
oc start-build "${BUILD_NAME}" -n "${NAMESPACE}" --from-dir="${REPO_ROOT}" --follow

IMAGE="$(oc get istag "${BUILD_NAME}:latest" -n "${NAMESPACE}" -o jsonpath='{.image.dockerImageReference}')"
[ -n "${IMAGE}" ] || die "the build produced no image tag"
say "image ${IMAGE}"

say "RBAC and Deployment"
# deploy.yaml's image line is a placeholder for a published build; override it here.
oc apply -f "${REPO_ROOT}/deploy.yaml" -n "${NAMESPACE}"
oc set image "deployment/${BUILD_NAME}" manager="${IMAGE}" -n "${NAMESPACE}"
oc rollout status "deployment/${BUILD_NAME}" -n "${NAMESPACE}" --timeout=180s

say "prerequisites the controller needs before a NestedEnvironment will converge"
if oc get lease.vspherecapacitymanager.splat.io -n "${NAMESPACE}" >/dev/null 2>&1; then
  leases="$(oc get lease.vspherecapacitymanager.splat.io -n "${NAMESPACE}" --no-headers 2>/dev/null | wc -l | tr -d ' ')"
  printf '  leases in %s: %s\n' "${NAMESPACE}" "${leases}"
  [ "${leases}" = "0" ] && printf '  (none: a NestedEnvironment will sit in ErrLeasePending until one exists)\n'
else
  printf '  the vspherecapacitymanager.splat.io Lease CRD is NOT installed on this cluster\n'
fi
if oc get secret "${SECRET}" -n "${NAMESPACE}" >/dev/null 2>&1; then
  keys="$(oc get secret "${SECRET}" -n "${NAMESPACE}" -o jsonpath='{.data}' | tr ',' '\n' | sed 's/[":{}]//g' | tr -d ' ' | sort | tr '\n' ' ')"
  printf '  secret %s keys: %s\n' "${SECRET}" "${keys}"
  case "${keys}" in
    *username*password*) ;;
    *) printf '  (needs username AND password)\n' ;;
  esac
else
  printf '  secret %s is MISSING\n' "${SECRET}"
  printf '  create it with:\n'
  printf '    oc create secret generic %s -n %s --from-literal=username=... --from-literal=password=...\n' "${SECRET}" "${NAMESPACE}"
fi

say "controller"
oc get pods -n "${NAMESPACE}" -l app="${BUILD_NAME}"
printf '\n  logs: oc logs -n %s deploy/%s -f\n' "${NAMESPACE}" "${BUILD_NAME}"
printf '  then: oc get nestedenv -n %s\n' "${NAMESPACE}"
