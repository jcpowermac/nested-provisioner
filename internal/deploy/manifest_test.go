/*
Copyright 2026 The nested-provisioner Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package deploy holds tests for the deployment manifest. There is no code
// here: deploy.yaml is the deliverable, and these assertions are what keep it
// honest (pinned image, namespaced RBAC, no cluster-wide grants).
package deploy

import (
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

func docs(t *testing.T) []map[string]any {
	t.Helper()
	f, err := os.Open("../../deploy.yaml")
	if err != nil {
		t.Fatalf("open deploy.yaml: %v", err)
	}
	defer f.Close()

	var out []map[string]any
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			if err.Error() == "EOF" {
				break
			}
			t.Fatalf("decode deploy.yaml: %v", err)
		}
		if len(m) == 0 {
			continue
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		t.Fatal("deploy.yaml has no documents")
	}
	return out
}

func kinds(t *testing.T) map[string]map[string]any {
	t.Helper()
	byKind := map[string]map[string]any{}
	for _, d := range docs(t) {
		kind, _ := d["kind"].(string)
		byKind[kind] = d
	}
	return byKind
}

func TestManifestHasTheRequiredObjects(t *testing.T) {
	byKind := kinds(t)
	for _, want := range []string{"ServiceAccount", "Role", "RoleBinding", "Deployment"} {
		if _, ok := byKind[want]; !ok {
			t.Errorf("deploy.yaml is missing a %s", want)
		}
	}
}

// A ClusterRole would give one CI component the ability to read every job's
// Secrets and Leases; the controller must work inside its own namespace.
func TestManifestGrantsNothingClusterWide(t *testing.T) {
	for _, forbidden := range []string{"ClusterRole", "ClusterRoleBinding"} {
		for _, d := range docs(t) {
			if d["kind"] == forbidden {
				t.Errorf("deploy.yaml contains a %s; the controller must be namespaced (design §13.6)", forbidden)
			}
		}
	}
}

func TestRoleHasTheVerbsTheReconcilerNeeds(t *testing.T) {
	byKind := kinds(t)
	role, ok := byKind["Role"]
	if !ok {
		t.Fatal("no Role")
	}
	raw, err := sigsyaml.Marshal(role)
	if err != nil {
		t.Fatalf("marshal role: %v", err)
	}
	var r rbacv1.Role
	if err := sigsyaml.Unmarshal(raw, &r); err != nil {
		t.Fatalf("unmarshal role: %v", err)
	}

	needed := map[string][]string{
		"nestedenvironments":            {"get", "list", "watch", "update", "patch"},
		"nestedenvironments/status":     {"update", "patch"},
		"nestedenvironments/finalizers": {"update"},
		"leases":                        {"get"},
		"secrets":                       {"get"},
		"events":                        {"create"},
	}
	for resource, verbs := range needed {
		found := false
		for _, rule := range r.Rules {
			for _, res := range rule.Resources {
				if res != resource {
					continue
				}
				found = true
				for _, v := range verbs {
					ok := false
					for _, have := range rule.Verbs {
						if have == v {
							ok = true
						}
					}
					if !ok {
						t.Errorf("role grants %q but not %q", resource, v)
					}
				}
			}
		}
		if !found {
			t.Errorf("role does not grant %q at all", resource)
		}
	}
	// Secrets are read-only: the controller must never write them.
	for _, rule := range r.Rules {
		for _, res := range rule.Resources {
			if res == "secrets" {
				for _, v := range rule.Verbs {
					if v != "get" {
						t.Errorf("role grants %q on secrets; only get is needed", v)
					}
				}
			}
		}
	}
}

func TestDeploymentUsesAPinnedImage(t *testing.T) {
	byKind := kinds(t)
	d, ok := byKind["Deployment"]
	if !ok {
		t.Fatal("no Deployment")
	}
	raw, err := sigsyaml.Marshal(d)
	if err != nil {
		t.Fatalf("marshal deployment: %v", err)
	}
	var dep appsv1.Deployment
	if err := sigsyaml.Unmarshal(raw, &dep); err != nil {
		t.Fatalf("unmarshal deployment: %v", err)
	}
	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("expected one container, got %d", len(dep.Spec.Template.Spec.Containers))
	}
	img := dep.Spec.Template.Spec.Containers[0].Image
	tag := img[strings.LastIndex(img, ":")+1:]
	if tag == "" || tag == img || tag == "latest" {
		t.Errorf("image %q is not pinned to a version tag", img)
	}
	if dep.Spec.Template.Spec.ServiceAccountName == "" {
		t.Error("deployment has no serviceAccountName")
	}
	if dep.Spec.Template.Spec.Containers[0].SecurityContext == nil ||
		dep.Spec.Template.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation == nil {
		t.Error("container has no securityContext")
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Error("a single replica with leader election is the intended shape; got something else")
	}
}

func TestDeploymentWiresTheReconcileConcurrencyFlag(t *testing.T) {
	byKind := kinds(t)
	raw, err := sigsyaml.Marshal(byKind["Deployment"])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var dep appsv1.Deployment
	if err := sigsyaml.Unmarshal(raw, &dep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	joined := strings.Join(dep.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(joined, "--max-concurrent-reconciles") {
		t.Errorf("args %q do not set --max-concurrent-reconciles (design §14.1)", joined)
	}
}

func TestNamespaceMatchesTheLeaseNamespace(t *testing.T) {
	byKind := kinds(t)
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding", "Deployment"} {
		obj, ok := byKind[kind]
		if !ok {
			continue
		}
		meta, _ := obj["metadata"].(map[string]any)
		if ns, _ := meta["namespace"].(string); ns != "vsphere-infra-helpers" {
			t.Errorf("%s namespace = %q, want vsphere-infra-helpers", kind, ns)
		}
	}
	// And the namespace object itself, if present, must agree.
	if ns, ok := byKind["Namespace"]; ok {
		meta, _ := ns["metadata"].(map[string]any)
		if got, _ := meta["name"].(string); got != "vsphere-infra-helpers" {
			t.Errorf("Namespace name = %q", got)
		}
	}
}
