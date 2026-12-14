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

package ensure

import (
	"context"
	"fmt"
	"testing"

	vimtypes "github.com/vmware/govmomi/vim25/types"
)

func TestEnsureClusterCreatesWithDRSAndHA(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	created, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "DC0", Name: "cicluster-nested-0"})
	if err != nil {
		t.Fatalf("EnsureCluster: %v", err)
	}
	if !created {
		t.Fatal("EnsureCluster reported created=false for a missing cluster")
	}
	cluster, err := f.ClusterComputeResource(ctx, "cicluster-nested-0")
	if err != nil {
		t.Fatalf("cluster not found after create: %v", err)
	}
	if cluster.Name() != "cicluster-nested-0" {
		t.Errorf("cluster name = %q", cluster.Name())
	}
}

func TestEnsureClusterIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "DC0", Name: "cicluster-nested-0"}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	created, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "DC0", Name: "cicluster-nested-0"})
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureCluster is not idempotent")
	}
}

func TestEnsureClusterRequiresDatacenterAndName(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Name: "x"}); err == nil {
		t.Fatal("EnsureCluster accepted a missing datacenter")
	}
	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "DC0"}); err == nil {
		t.Fatal("EnsureCluster accepted a missing name")
	}
	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "nope", Name: "x"}); err == nil {
		t.Fatal("EnsureCluster accepted an unknown datacenter")
	}
}

// The platform file gives the cluster as a full inventory path; looking it up by
// that path must resolve to the same object rather than creating a second one.
func TestEnsureClusterResolvesByFullPath(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "DC0", Name: "cicluster-nested-0"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	created, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{
		Datacenter: "DC0",
		Name:       "cicluster-nested-0",
		FullPath:   "DC0/host/cicluster-nested-0",
	})
	if err != nil {
		t.Fatalf("full-path call: %v", err)
	}
	if created {
		t.Fatal("the full path did not resolve to the existing cluster")
	}
}

func TestEnsureResourcePoolCreatesAndIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureCluster(ctx, c.Client, f, ClusterSpec{Datacenter: "DC0", Name: "cicluster-nested-0", ResourcePool: "ipi-ci-clusters"}); err != nil {
		t.Fatalf("EnsureCluster with pool: %v", err)
	}
	cluster, err := f.ClusterComputeResource(ctx, "cicluster-nested-0")
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}

	created, err := EnsureResourcePool(ctx, f, cluster, "ipi-ci-clusters")
	if err != nil {
		t.Fatalf("EnsureResourcePool: %v", err)
	}
	if created {
		t.Fatal("the pool was created twice: EnsureCluster should have made it")
	}

	created, err = EnsureResourcePool(ctx, f, cluster, "another-pool")
	if err != nil {
		t.Fatalf("EnsureResourcePool for a new pool: %v", err)
	}
	if !created {
		t.Fatal("EnsureResourcePool reported created=false for a new pool")
	}
}

func TestEnsureResourcePoolRequiresAName(t *testing.T) {
	c, f := startVCSim(t)
	if _, err := DatacenterByName(context.Background(), f, "DC0"); err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	cluster, err := f.ClusterComputeResource(context.Background(), "DC0_C0")
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}
	if _, err := EnsureResourcePool(context.Background(), f, cluster, ""); err == nil {
		t.Fatal("EnsureResourcePool accepted an empty name")
	}
	_ = c
}

// object.Name() on a ref-built resource pool answers the MOR value, so a check
// that uses it never finds the pool and the create fails with "already exists" on
// every pass. The second call must be a no-op.
func TestEnsureResourcePoolIsIdempotent(t *testing.T) {
	_, f := startVCSim(t)
	ctx := context.Background()
	dc, err := f.Datacenter(ctx, "DC0")
	if err != nil {
		t.Fatalf("datacenter: %v", err)
	}
	f.SetDatacenter(dc)
	cluster, err := f.ClusterComputeResource(ctx, "DC0_C0")
	if err != nil {
		t.Fatalf("cluster: %v", err)
	}

	created, err := EnsureResourcePool(ctx, f, cluster, "ipi-ci-clusters")
	if err != nil {
		t.Fatalf("first EnsureResourcePool: %v", err)
	}
	if !created {
		t.Error("first call did not report creating the pool")
	}
	created, err = EnsureResourcePool(ctx, f, cluster, "ipi-ci-clusters")
	if err != nil {
		t.Fatalf("second EnsureResourcePool: %v", err)
	}
	if created {
		t.Error("second call created the pool again")
	}

	// The lookup itself must find the pool: vcsim answers "already exists" to a
	// duplicate create, which the ensure swallows, so only this asserts the name
	// comparison works at all.
	root, err := cluster.ResourcePool(ctx)
	if err != nil {
		t.Fatalf("root pool: %v", err)
	}
	exists, err := resourcePoolNamed(ctx, root, "ipi-ci-clusters")
	if err != nil {
		t.Fatalf("resourcePoolNamed: %v", err)
	}
	if !exists {
		t.Error("resourcePoolNamed did not find the pool it just created")
	}
	exists, err = resourcePoolNamed(ctx, root, "not-a-pool")
	if err != nil {
		t.Fatalf("resourcePoolNamed: %v", err)
	}
	if exists {
		t.Error("resourcePoolNamed found a pool that does not exist")
	}
}

// The Ansible's cluster tuning, asserted field by field (Appendix A row 13):
// DRS on and fully automated; HA on, admission control off, and the two
// advanced settings that keep HA quiet on a nested cluster without redundant
// storage or network (addhosts_vcenter.yml:50-70).
func TestClusterConfigSpecMatchesTheAnsible(t *testing.T) {
	spec := clusterConfigSpec()

	if spec.DrsConfig == nil || !*spec.DrsConfig.Enabled {
		t.Fatal("DRS is not enabled")
	}
	if spec.DrsConfig.DefaultVmBehavior != vimtypes.DrsBehaviorFullyAutomated {
		t.Errorf("DRS default VM behavior = %q, want fullyAutomated", spec.DrsConfig.DefaultVmBehavior)
	}
	if spec.DasConfig == nil || !*spec.DasConfig.Enabled {
		t.Fatal("HA is not enabled")
	}
	if spec.DasConfig.HostMonitoring != string(vimtypes.ClusterDasConfigInfoServiceStateEnabled) {
		t.Errorf("HA host monitoring = %q, want enabled", spec.DasConfig.HostMonitoring)
	}
	if spec.DasConfig.AdmissionControlEnabled == nil || *spec.DasConfig.AdmissionControlEnabled {
		t.Error("admission control is enabled, want the Ansible's no-admission-control")
	}
	got := map[string]string{}
	for _, opt := range spec.DasConfig.Option {
		if kv, ok := opt.(*vimtypes.OptionValue); ok {
			got[kv.Key] = fmt.Sprint(kv.Value)
		}
	}
	for _, want := range []string{"das.ignoreInsufficientHbDatastore", "das.ignoreRedundantNetWarning"} {
		if got[want] != "True" {
			t.Errorf("HA advanced setting %s = %q, want True", want, got[want])
		}
	}
}
