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

package vsphere

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaseGVK is the vsphere-capacity-manager Lease. Reading it as unstructured
// keeps this operator off another operator's API package, so the two can move
// independently.
var LeaseGVK = schema.GroupVersionKind{
	Group: "vspherecapacitymanager.splat.io", Version: "v1", Kind: "Lease",
}

// ErrLeasePending means the Lease exists but has not been fulfilled yet.
var ErrLeasePending = errors.New("vsphere: lease is not fulfilled yet")

// Target is everything needed to reach the leased vCenter for one environment,
// including the placement of the VMs we deploy *into* that vCenter.
//
// The distinction matters: these are the hosting placement from the Lease. The
// datacenter and cluster names in the NestedEnvironment spec are the ones we
// create inside the nested vCenter, which does not exist yet when the ESXi and
// vCenter appliances are cloned.
type Target struct {
	Config Config
	// Datacenter is the leased datacenter basename to place appliances in.
	Datacenter string
	// Cluster is the leased computeCluster basename.
	Cluster string
	// Networks are the leased portgroup basenames.
	Networks []string
	// Datastore is the lease's datastore basename, empty when the lease does not
	// name one (the clone then uses the template's).
	Datastore string
}

// CredentialKey is the prefix a credential secret uses for one vCenter: the
// server as the secret spells it, without scheme, userinfo or path. It is exported
// because every reader of those credentials must agree on the spelling — the
// sweep builds its own Config and would otherwise look for flat keys again.
func CredentialKey(server string) string {
	key := strings.TrimSpace(server)
	key = strings.TrimPrefix(key, "https://")
	key = strings.TrimPrefix(key, "http://")
	if i := strings.IndexByte(key, '/'); i >= 0 {
		key = key[:i]
	}
	if i := strings.LastIndexByte(key, '@'); i >= 0 {
		key = key[i+1:]
	}
	return strings.TrimSuffix(key, "/")
}

// Resolve reads the environment's Lease and credential Secret and returns the
// connection target. A lease that has not been fulfilled is ErrLeasePending,
// which callers treat as transient rather than as a failure.
func Resolve(ctx context.Context, c client.Client, leaseName, leaseNamespace, secretName, secretNamespace string) (Target, error) {
	if c == nil {
		return Target{}, fmt.Errorf("vsphere: no client configured")
	}
	if leaseNamespace == "" {
		leaseNamespace = secretNamespace
	}

	lease := &unstructured.Unstructured{}
	lease.SetGroupVersionKind(LeaseGVK)
	if err := c.Get(ctx, types.NamespacedName{Name: leaseName, Namespace: leaseNamespace}, lease); err != nil {
		return Target{}, fmt.Errorf("vsphere: get lease %s/%s: %w", leaseNamespace, leaseName, err)
	}

	placement := LeasePlacement(lease)
	if placement.Server == "" || placement.Server == "pending" {
		return Target{}, fmt.Errorf("%w: lease %q has server %q", ErrLeasePending, leaseName, placement.Server)
	}

	var secret corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Name: secretName, Namespace: secretNamespace}, &secret); err != nil {
		return Target{}, fmt.Errorf("vsphere: get secret %q: %w", secretName, err)
	}
	// The cloud-provider secret names one vCenter per key — the cluster's own
	// kube-system/vsphere-creds holds "<vcenter>.username"/"<vcenter>.password" for
	// every vCenter it knows. The lease's server selects the pair, so with several
	// vCenters there is exactly one right answer and no guessing.
	key := CredentialKey(placement.Server)
	user := string(secret.Data[key+".username"])
	password := string(secret.Data[key+".password"])
	if user == "" || password == "" {
		return Target{}, fmt.Errorf("vsphere: secret %q has no credentials for the leased vCenter %q: expected %q and %q",
			secretName, key, key+".username", key+".password")
	}

	return Target{
		Config:     Config{URL: placement.Server, Username: user, Password: password, Insecure: true},
		Datacenter: placement.Datacenter,
		Cluster:    placement.Cluster,
		Networks:   placement.Networks,
		Datastore:  placement.Datastore,
	}, nil
}

// Placement is where a Lease says its objects live, with the paths cut down to
// the names vSphere addresses them by.
//
// It is exported because the GC sweep reads leases whose environment is gone: no
// CR is left to resolve, so the lease is the only statement of which vCenter and
// datacenter to look in (design §5.7, §14.6).
type Placement struct {
	Server     string
	Datacenter string
	Cluster    string
	Networks   []string
	Datastore  string
}

// LeasePlacement reads the placement out of a Lease's status, falling back to
// the first pool entry for leases that only fill status.poolInfo (the
// multi-pool form).
func LeasePlacement(lease *unstructured.Unstructured) Placement {
	server, _, _ := unstructured.NestedString(lease.Object, "status", "server")
	topology, _, _ := unstructured.NestedMap(lease.Object, "status", "topology")
	if pools, _, _ := unstructured.NestedSlice(lease.Object, "status", "poolInfo"); len(pools) > 0 {
		if m, ok := pools[0].(map[string]any); ok && len(topology) == 0 {
			if server == "" {
				server, _, _ = unstructured.NestedString(m, "server")
			}
			topology, _, _ = unstructured.NestedMap(m, "topology")
		}
	}
	datastore, _ := topology["datastore"].(string)
	datacenter, _ := topology["datacenter"].(string)
	cluster, _ := topology["computeCluster"].(string)
	var networks []string
	if raw, ok := topology["networks"].([]any); ok {
		for _, n := range raw {
			if v, ok := n.(string); ok && v != "" {
				networks = append(networks, baseName(v))
			}
		}
	}
	return Placement{
		Server:     server,
		Datacenter: baseName(datacenter),
		Cluster:    baseName(cluster),
		Networks:   networks,
		Datastore:  baseName(datastore),
	}
}

// baseName turns an inventory path into the name vSphere uses: "/DC0/datastore/ds"
// -> "ds". An empty input stays empty.
func baseName(p string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(p), "/")
	if trimmed == "" {
		return ""
	}
	name := path.Base(trimmed)
	if name == "." || name == "/" {
		return ""
	}
	return name
}
