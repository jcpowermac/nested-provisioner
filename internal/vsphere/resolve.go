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
	"net/url"
	"path"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
)

// Target is everything needed to reach the hosting vCenter for one environment,
// including the placement of the VMs we deploy *into* that vCenter.
//
// The distinction matters: this is the hosting placement, and it comes from
// spec.deploymentTarget alone. The datacenter and cluster names in the
// NestedEnvironment's failureDomains are the ones we create inside the nested
// vCenter, which does not exist yet when the ESXi and vCenter appliances are
// cloned.
type Target struct {
	Config Config
	// Datacenter is the datacenter basename to place appliances in.
	Datacenter string
	// Cluster is the computeCluster basename.
	Cluster string
	// Networks are the portgroup basenames, in the order the CR lists them
	// because the clone maps them onto the NICs in order.
	Networks []string
	// Datastore is the datastore basename.
	Datastore string
}

// ErrNoCredentials is the Secret exists but does not hold the pair the
// deployment target's server selects. Waiting cannot add a key, so preflight
// reports this as terminal instead of retrying until the budget expires.
var ErrNoCredentials = errors.New("vsphere: no credentials for the deployment target's vCenter")

// CredentialKey is the prefix a credential secret uses for one vCenter: the
// server as the secret spells it, without scheme, userinfo or path. It is exported
// because every reader of those credentials must agree on the spelling — the
// sweep builds its own Config from the same keys and would otherwise look for
// flat keys again.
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

// serverURL is the endpoint to connect to, with any userinfo removed. govmomi
// prefers credentials embedded in the URL over Config.Username/Password, so a
// server spelled "user:pass@vc" would bypass the Secret and run as that user.
func serverURL(server string) string {
	s := strings.TrimSpace(server)
	if !strings.Contains(s, "://") {
		// The spelling govmomi itself applies before parsing.
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return server
	}
	u.User = nil
	return u.String()
}

// ResolveFor reads the environment's credential Secret and returns the
// connection target. Placement comes from spec.deploymentTarget and nowhere
// else: no Lease is read, so an environment without one provisions normally
// (design §13.3).
func ResolveFor(ctx context.Context, c client.Client, env *v1alpha1.NestedEnvironment) (Target, error) {
	if c == nil {
		return Target{}, fmt.Errorf("vsphere: no client configured")
	}
	want := env.Spec.DeploymentTarget

	var secret corev1.Secret
	name := env.Spec.CredentialsSecret.Name
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: env.Namespace}, &secret); err != nil {
		return Target{}, fmt.Errorf("vsphere: get secret %q: %w", name, err)
	}
	// The cloud-provider secret names one vCenter per key — the cluster's own
	// kube-system/vsphere-creds holds "<vcenter>.username"/"<vcenter>.password" for
	// every vCenter it knows. The deployment target's server selects the pair, so
	// with several vCenters there is exactly one right answer and no guessing.
	key := CredentialKey(want.Server)
	user := string(secret.Data[key+".username"])
	password := string(secret.Data[key+".password"])
	if user == "" || password == "" {
		return Target{}, fmt.Errorf("%w: secret %q has no %q and %q", ErrNoCredentials, name, key+".username", key+".password")
	}

	networks := make([]string, 0, len(want.Networks))
	for _, n := range want.Networks {
		networks = append(networks, baseName(n))
	}
	return Target{
		Config:     Config{URL: serverURL(want.Server), Username: user, Password: password, Insecure: true},
		Datacenter: baseName(want.Datacenter),
		Cluster:    baseName(want.ComputeCluster),
		Networks:   networks,
		Datastore:  baseName(want.Datastore),
	}, nil
}

// ServersIn is the inventory a cloud-provider credential Secret describes: one
// server per "<server>.username" key, sorted, plus the password keys that name no
// username so the caller can say which vCenter it is not covering.
//
// The key set is the only record of where this operator has been, so it is how
// teardown finds the VMs of an environment whose spec no longer says where they
// are, and how the GC sweep decides its blast radius (design §8, §14.6).
func ServersIn(secret *corev1.Secret) (servers, orphanedPasswords []string) {
	for key := range secret.Data {
		server, ok := strings.CutSuffix(key, ".username")
		if !ok {
			server, isPassword := strings.CutSuffix(key, ".password")
			if _, paired := secret.Data[server+".username"]; isPassword && !paired {
				orphanedPasswords = append(orphanedPasswords, key)
			}
			continue
		}
		if strings.TrimSpace(server) == "" {
			continue
		}
		servers = append(servers, server)
	}
	sort.Strings(servers)
	sort.Strings(orphanedPasswords)
	return servers, orphanedPasswords
}

// CredentialFor builds the connection for one server the Secret names. The key is
// a bare host:port — govmomi defaults that to https, which is the only scheme a
// vCenter serves. CredentialKey also strips any userinfo, so a key spelled with
// credentials cannot bypass the Secret.
func CredentialFor(secret *corev1.Secret, server string) (Config, error) {
	key := CredentialKey(server)
	cfg := Config{
		URL:      key,
		Username: string(secret.Data[key+".username"]),
		Password: string(secret.Data[key+".password"]),
		Insecure: true,
	}
	if cfg.Username == "" || cfg.Password == "" {
		return cfg, fmt.Errorf("secret %q has no credentials for %q: expected %q and %q",
			secret.Name, key, key+".username", key+".password")
	}
	return cfg, nil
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
