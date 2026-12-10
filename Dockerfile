# Build the manager binary.
#
# The builder must satisfy go.mod's `go` directive: a lower toolchain fails before
# compiling anything, which is how this image was broken. GO_IMAGE is overridable
# because docker.io rate-limits anonymous pulls; a cluster with a mirrored builder
# (e.g. registry.access.redhat.com/ubi9/go-toolset) passes its own reference.
ARG GO_IMAGE=golang:1.27
FROM ${GO_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH

# A working directory any builder base can write to: go-toolset runs as uid 1001,
# which cannot write the root-owned /workspace a golang image would leave.
WORKDIR /tmp/build
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY cmd/main.go cmd/main.go
COPY api/ api/
COPY internal/ internal/

# Build
# the GOARCH has not a default value to allow the binary be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH}     go build -trimpath -ldflags="-s -w" -o /tmp/manager cmd/main.go
# A static binary on a minimal Red Hat base: it comes from a registry an OpenShift
# cluster can always reach, unlike gcr.io, and carries no shell or package manager
# to keep current.
FROM registry.access.redhat.com/ubi9/ubi-micro:latest
WORKDIR /
COPY --from=builder /tmp/manager .
# Non-root, and OpenShift would assign a random UID anyway.
USER 65532:65532
ENTRYPOINT ["/manager"]
