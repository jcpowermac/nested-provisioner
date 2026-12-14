#!/bin/bash

# Builds the controller image on the cluster from the public git repository and
# installs it, with no local docker and no registry push:
#
#   KUBECONFIG=<build-farm kubeconfig> ./deploy/build.sh
#
# Converges deploy/buildconfig.yaml (ImageStream + Git-source BuildConfig),
# runs one build, waits for it, and then runs the installer with the built
# image. The build takes a few minutes; --follow prints the build log.
#
# The result lives in the farm's emptyDir-backed internal registry: it is the
# build mechanism, not durable storage (see deploy/buildconfig.yaml's header).
# Production keeps a pinned quay ref.

set -o nounset
set -o errexit
set -o pipefail

cd "$(dirname "$0")/.."
NS=vsphere-infra-helpers

# A BuildConfig created with a different source type (the hand-made binary
# one, before this file existed) cannot be merged into a Git source: replace it
# outright. A BuildConfig is stateless, so nothing is lost but old build logs.
if ! oc apply -f deploy/buildconfig.yaml; then
	echo "replacing the existing BuildConfig, its source type differs"
	oc delete bc nested-provisioner -n "$NS" --ignore-not-found=true
	oc apply -f deploy/buildconfig.yaml
fi

oc start-build nested-provisioner -n "$NS" --follow

# The internal registry's pullable form of the image stream.
IMAGE=image-registry.openshift-image-registry.svc:5000/${NS}/nested-provisioner:latest
IMAGE="$IMAGE" ./deploy/install.sh

# The deployment pins the mutable :latest tag, so a fresh build under the same
# tag does not change its spec — nothing would restart — and imagePullPolicy
# only re-pulls on a container start. The rollout is explicit, because rolling
# to what was just built is the point of this script.
oc rollout restart deploy/nested-provisioner -n "$NS"
oc rollout status deploy/nested-provisioner -n "$NS" --timeout=300s
