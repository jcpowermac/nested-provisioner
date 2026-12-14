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
// honest (pinned image, namespaced RBAC except for one read-only namespace
// existence check, no other cluster-scoped grant).
package deploy

import (
	"os"
	"os/exec"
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

// The only cluster-scoped grant is the sweep's read-only namespace existence
// check: a ClusterRole for anything else would give one CI component the ability
// to read every job's Secrets (design §13.6, §14.6).
func TestManifestHasExactlyOneClusterReadGrant(t *testing.T) {
	var clusterRoles, clusterRoleBindings int
	for _, d := range docs(t) {
		switch d["kind"] {
		case "ClusterRole":
			clusterRoles++
			raw, err := sigsyaml.Marshal(d)
			if err != nil {
				t.Fatalf("marshal clusterrole: %v", err)
			}
			var r rbacv1.ClusterRole
			if err := sigsyaml.Unmarshal(raw, &r); err != nil {
				t.Fatalf("unmarshal clusterrole: %v", err)
			}
			if len(r.Rules) != 1 {
				t.Errorf("ClusterRole has %d rules, want exactly 1", len(r.Rules))
			}
			for _, rule := range r.Rules {
				if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "" {
					t.Errorf("ClusterRole API groups = %v, want [\"\"]", rule.APIGroups)
				}
				if len(rule.Resources) != 1 || rule.Resources[0] != "namespaces" {
					t.Errorf("ClusterRole resources = %v, want [namespaces]", rule.Resources)
				}
				if len(rule.Verbs) != 1 || rule.Verbs[0] != "get" {
					t.Errorf("ClusterRole verbs = %v, want [get]", rule.Verbs)
				}
			}
		case "ClusterRoleBinding":
			clusterRoleBindings++
		}
	}
	if clusterRoles != 1 || clusterRoleBindings != 1 {
		t.Fatalf("deploy.yaml has %d ClusterRole(s) and %d ClusterRoleBinding(s), want one of each",
			clusterRoles, clusterRoleBindings)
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

// The install script is a deliverable like deploy.yaml: this keeps it present,
// executable and syntactically valid without a cluster.
func TestInstallScriptIsValid(t *testing.T) {
	info, err := os.Stat("../../deploy/install.sh")
	if err != nil {
		t.Fatalf("deploy/install.sh: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Error("deploy/install.sh is not executable")
	}
	cmd := exec.Command("bash", "-n", "../../deploy/install.sh")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n deploy/install.sh: %v: %s", err, out)
	}
}

// The cluster-build path is a deliverable too: the BuildConfig must keep its
// Git source and stream output, and the script must stay valid bash.
func TestBuildConfigAndScript(t *testing.T) {
	doc, err := os.ReadFile("../../deploy/buildconfig.yaml")
	if err != nil {
		t.Fatalf("read buildconfig.yaml: %v", err)
	}
	if !strings.Contains(string(doc), "uri: https://github.com/jcpowermac/nested-provisioner.git") {
		t.Error("buildconfig.yaml lost its git source")
	}
	if !strings.Contains(string(doc), "name: nested-provisioner:latest") {
		t.Error("buildconfig.yaml does not output to the image stream")
	}
	cmd := exec.Command("bash", "-n", "../../deploy/build.sh")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n deploy/build.sh: %v: %s", err, out)
	}
	if info, err := os.Stat("../../deploy/build.sh"); err != nil || info.Mode()&0o111 == 0 {
		t.Error("deploy/build.sh is missing or not executable")
	}
}
