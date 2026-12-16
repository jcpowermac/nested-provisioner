#!/bin/bash

# Installs the NestedEnvironment controller on the cluster $KUBECONFIG points
# at. Idempotent: every step is an oc apply or a status read, so the GitOps
# periodic (design §13.2) — or a human — can run it as often as needed.
#
#   KUBECONFIG=<build-farm kubeconfig> ./deploy/install.sh
#   IMAGE=<registry/image:tag> ./deploy/install.sh   # override deploy.yaml's image
#
# The CRD is applied before anything that references it and must be Established
# before the controller starts watching: a stale CRD silently strips unknown
# fields like spec.sharedDatastore out of applied CRs (found live).
#
# The credential Secret (nested-vcenter) is verified, never created: it is
# written by hand (design §13.3) and this script must never know its contents.

set -o nounset
set -o errexit
set -o pipefail

cd "$(dirname "$0")/.."
NS=vsphere-infra-helpers
CRD=config/crd/bases/nested.openshift.io_nestedenvironments.yaml
IMAGE="${IMAGE:-}"

oc apply -f "$CRD"

# Wait for the CRD to be Established before the controller starts watching: a
# stale CRD silently strips unknown fields like spec.sharedDatastore out of
# applied CRs (found live). Starting the pod against one loses those fields, so
# this fails the run instead.
established=""
for _ in $(seq 1 30); do
	if [[ "$(oc get crd nestedenvironments.nested.openshift.io \
		-o jsonpath='{.status.conditions[?(@.type=="Established")].status}' 2>/dev/null)" == "True" ]]; then
		established=yes
		break
	fi
	sleep 2
done
if [[ -z "$established" ]]; then
	echo "ERROR: CRD nestedenvironments.nested.openshift.io is not Established after 60s:" \
		"the controller would watch a stale schema, so nothing was deployed" >&2
	exit 1
fi

# With an IMAGE override, substitute it into the streamed manifest so a re-run
# with the same IMAGE is a no-op: oc set image after the apply would round-trip
# through deploy.yaml's pinned ref and restart the pod on every GitOps apply.
# Without one, deploy.yaml's pinned ref is the truth.
if [[ -n "$IMAGE" ]]; then
	oc apply -f <(sed "s|^[[:space:]]*image: .*|          image: ${IMAGE}|" deploy.yaml)
else
	oc apply -f deploy.yaml
fi

oc rollout status deploy/nested-provisioner -n "$NS" --timeout=300s

# Verified, never created.
if ! oc get secret nested-vcenter -n "$NS" >/dev/null 2>&1; then
	echo "WARNING: secret $NS/nested-vcenter does not exist; environments will" \
		"degrade until it is written by hand (design §13.3)"
fi

echo "installed: CRD established, deployment available in $NS"
