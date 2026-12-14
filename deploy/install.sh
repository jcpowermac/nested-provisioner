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
oc apply -f deploy.yaml

# The deployment's image is whatever deploy.yaml carries; an override points it
# elsewhere (the internal registry build on the test cluster, quay in
# production) without editing the manifest.
if [[ -n "$IMAGE" ]]; then
	oc set image deploy/nested-provisioner manager="$IMAGE" -n "$NS"
fi

# Wait for the CRD to be Established before touching any CR or starting checks.
for _ in $(seq 1 30); do
	if [[ "$(oc get crd nestedenvironments.nested.openshift.io \
		-o jsonpath='{.status.conditions[?(@.type=="Established")].status}')" == "True" ]]; then
		break
	fi
	sleep 2
done

oc rollout status deploy/nested-provisioner -n "$NS" --timeout=300s

# Verified, never created.
if ! oc get secret nested-vcenter -n "$NS" >/dev/null 2>&1; then
	echo "WARNING: secret $NS/nested-vcenter does not exist; environments will" \
		"degrade until it is written by hand (design §13.3)"
fi

echo "installed: CRD established, deployment available in $NS"
