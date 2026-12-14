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
	"strings"

	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// NasMountSpec is one NFS export to mount as a datastore on one host. It is
// the host-shaped translation of spec.sharedDatastore.nfs, with the datastore
// name filled in: the export path's last component, which is the name ESXi
// would give the mount anyway and what install-config references.
type NasMountSpec struct {
	// Name is the datastore name the host will see.
	Name string
	// RemoteServer is the NFS server's hostname or IP address.
	RemoteServer string
	// RemotePath is the export path on the server, starting with "/".
	RemotePath string
	// Type is "nfs3" or "nfs41".
	Type string
	// AccessMode is the HostMountMode: "read" or "readWrite".
	AccessMode string
}

// NasCreator is the host surface EnsureNfsDatastore needs: the names of the
// datastores mounted there, and the ability to mount an NFS export. Keeping it
// an interface is what lets the selection and idempotency logic run without a
// vCenter, the same split as VMFSCreator.
type NasCreator interface {
	Datastores(ctx context.Context) ([]string, error)
	CreateNas(ctx context.Context, spec NasMountSpec) error
}

// EnsureNfsDatastore mounts the export as a datastore on one host,
// idempotently: a datastore with that name is already mounted — whoever
// mounted it — and there is nothing to add. The Ansible mounted the same
// export on every host (create_datastore.yml:55-64).
func EnsureNfsDatastore(ctx context.Context, creator NasCreator, spec NasMountSpec) (bool, error) {
	if creator == nil {
		return false, fmt.Errorf("ensure: no nas creator configured")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return false, fmt.Errorf("ensure: nfs datastore name is required")
	}
	if strings.TrimSpace(spec.RemoteServer) == "" {
		return false, fmt.Errorf("ensure: nfs datastore %q needs a server", spec.Name)
	}
	if !strings.HasPrefix(spec.RemotePath, "/") {
		return false, fmt.Errorf("ensure: nfs datastore %q needs an absolute path, got %q", spec.Name, spec.RemotePath)
	}
	if spec.Type == "" {
		spec.Type = "nfs41" // the reference's choice (group_vars/all.yml:24-30)
	}
	if spec.AccessMode == "" {
		spec.AccessMode = string(vimtypes.HostMountModeReadWrite)
	}

	existing, err := creator.Datastores(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: list datastores: %w", err)
	}
	for _, name := range existing {
		if name == spec.Name {
			return false, nil
		}
	}

	if err := creator.CreateNas(ctx, spec); err != nil {
		return false, fmt.Errorf("ensure: mount nfs datastore %q from %q: %w", spec.Name, spec.RemoteServer, err)
	}
	return true, nil
}
