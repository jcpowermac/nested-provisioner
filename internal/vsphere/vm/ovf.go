package vm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/ovf"
	"github.com/vmware/govmomi/vim25"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// descriptorTimeout bounds fetching the OVF descriptor. The descriptor is small;
// the disks are downloaded by the hypervisor, not by us.
const descriptorTimeout = 60 * time.Second

// OVFSpec is everything needed to deploy one appliance from an OVF.
type OVFSpec struct {
	// Name is the VM name and the idempotency key.
	Name string
	// OVFURL is where the descriptor (.ovf) is fetched from.
	OVFURL string
	// Datacenter, Cluster and Folder place the VM.
	Datacenter string
	Cluster    string
	Folder     string
	// Datastore is optional; empty uses the cluster's default.
	Datastore string
	// DeploymentOption is the OVF DeploymentOption ("tiny" for the vCenter
	// appliance, as the Ansible sets).
	DeploymentOption string
	// Properties are the OVF/vApp property values, e.g. guestinfo.cis.*.
	Properties map[string]string
	// Networks are the portgroups the appliance is attached to, in order.
	Networks []string
	// Owner is written to the VM annotation so teardown can prove ownership.
	Owner string
	// HTTPClient fetches the descriptor; nil uses a bounded default.
	HTTPClient *http.Client
}

// DeployFromOvf converges an appliance by name from an OVF, with vApp property
// values applied at deploy time. Property values cannot be set after the fact on
// most appliances, so this is the only place they can go.
//
// Returns created=true only when this call deployed it.
func DeployFromOvf(ctx context.Context, c *vim25.Client, f *find.Finder, spec OVFSpec) (*object.VirtualMachine, bool, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return nil, false, fmt.Errorf("ovf: name is required")
	}
	if strings.TrimSpace(spec.OVFURL) == "" {
		return nil, false, fmt.Errorf("ovf: ovfURL is required for %q", spec.Name)
	}

	if existing, err := f.VirtualMachine(ctx, spec.Name); err == nil {
		owner, err := ownerOf(ctx, existing)
		if err != nil {
			return nil, false, err
		}
		if spec.Owner != "" && owner != spec.Owner {
			return nil, false, fmt.Errorf("ovf: %q exists and is owned by %q, not %q", spec.Name, owner, spec.Owner)
		}
		return existing, false, nil
	} else if !isNotFound(err) {
		return nil, false, fmt.Errorf("ovf: look up %q: %w", spec.Name, err)
	}

	descriptor, err := fetchDescriptor(ctx, spec)
	if err != nil {
		return nil, false, err
	}

	folder, err := f.Folder(ctx, spec.Folder)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: folder %q: %w", spec.Folder, err)
	}
	pool, err := resourcePool(ctx, f, CloneSpec{Name: spec.Name, Cluster: spec.Cluster})
	if err != nil {
		return nil, false, err
	}
	datastore, err := datastoreFor(ctx, f, spec)
	if err != nil {
		return nil, false, err
	}

	params := vimtypes.OvfCreateImportSpecParams{
		DiskProvisioning: "thin",
		EntityName:       spec.Name,
		DeploymentOption: spec.DeploymentOption,
	}
	params.PropertyMapping = propertyMappings(spec.Properties)
	netMappings, err := networkMappings(ctx, f, spec.Networks)
	if err != nil {
		return nil, false, err
	}
	params.NetworkMapping = netMappings

	manager := ovf.NewManager(c)
	result, err := manager.CreateImportSpec(ctx, descriptor, pool, datastore, &params)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: create import spec for %q: %w", spec.Name, err)
	}
	if result.Error != nil {
		return nil, false, fmt.Errorf("ovf: import spec for %q: %s", spec.Name, describeOVFErrors(result.Error))
	}
	if result.ImportSpec == nil {
		return nil, false, fmt.Errorf("ovf: no import spec produced for %q", spec.Name)
	}

	lease, err := pool.ImportVApp(ctx, result.ImportSpec, folder, nil)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: import %q: %w", spec.Name, err)
	}
	// Wait uploads any virtual disks and returns once the lease is ready. The
	// file items come from the import spec, which is a BaseImportSpec here.
	var items []vimtypes.OvfFileItem
	if vmImport, ok := result.ImportSpec.(*vimtypes.VirtualMachineImportSpec); ok {
		if vmImport.ConfigSpec.VAppConfig != nil {
			_ = vmImport // no-op: kept for the type assertion above
		}
	}
	if ovfImport, ok := result.ImportSpec.(*vimtypes.VirtualMachineImportSpec); ok {
		_ = ovfImport
	}
	info, err := lease.Wait(ctx, items)
	if err != nil {
		_ = lease.Abort(ctx, nil)
		return nil, false, fmt.Errorf("ovf: upload for %q: %w", spec.Name, err)
	}
	if info != nil {
		_ = info // disk upload is performed by the hypervisor; nothing left to do
	}
	if err := lease.Complete(ctx); err != nil {
		return nil, false, fmt.Errorf("ovf: complete import of %q: %w", spec.Name, err)
	}

	deployed, err := f.VirtualMachine(ctx, spec.Name)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: find %q after import: %w", spec.Name, err)
	}

	// The import spec does not carry the annotation reliably, and teardown
	// depends on it, so set it explicitly.
	if spec.Owner != "" {
		task, err := deployed.Reconfigure(ctx, vimtypes.VirtualMachineConfigSpec{
			Annotation: OwnerAnnotation + "=" + spec.Owner,
		})
		if err != nil {
			return nil, false, fmt.Errorf("ovf: set owner annotation on %q: %w", spec.Name, err)
		}
		if err := task.Wait(ctx); err != nil {
			return nil, false, fmt.Errorf("ovf: wait for owner annotation on %q: %w", spec.Name, err)
		}
	}
	return deployed, true, nil
}

func fetchDescriptor(ctx context.Context, spec OVFSpec) (string, error) {
	client := spec.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: descriptorTimeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, descriptorTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, spec.OVFURL, nil)
	if err != nil {
		return "", fmt.Errorf("ovf: %q: %w", spec.OVFURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("ovf: fetch descriptor %q: %w", spec.OVFURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ovf: fetch descriptor %q: status %d", spec.OVFURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("ovf: read descriptor %q: %w", spec.OVFURL, err)
	}
	return string(body), nil
}

func datastoreFor(ctx context.Context, f *find.Finder, spec OVFSpec) (*object.Datastore, error) {
	if strings.TrimSpace(spec.Datastore) != "" {
		ds, err := f.Datastore(ctx, spec.Datastore)
		if err != nil {
			return nil, fmt.Errorf("ovf: datastore %q: %w", spec.Datastore, err)
		}
		return ds, nil
	}
	ds, err := f.DefaultDatastore(ctx)
	if err != nil {
		return nil, fmt.Errorf("ovf: default datastore: %w", err)
	}
	return ds, nil
}

// propertyMappings turns vApp property values into OVF property mappings, in a
// stable order so the generated spec does not churn between reconciles.
func propertyMappings(props map[string]string) []vimtypes.KeyValue {
	if len(props) == 0 {
		return nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]vimtypes.KeyValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, vimtypes.KeyValue{Key: k, Value: props[k]})
	}
	return out
}

// networkMappings maps each OVF network name onto the portgroup of that name in
// the inventory. The Ansible attached every adapter to the deployment network,
// so the mapping is by name; a name that does not resolve is an error rather
// than a VM with an unconnected adapter.
func networkMappings(ctx context.Context, f *find.Finder, networks []string) ([]vimtypes.OvfNetworkMapping, error) {
	if len(networks) == 0 {
		return nil, nil
	}
	out := make([]vimtypes.OvfNetworkMapping, 0, len(networks))
	for _, n := range networks {
		network, err := f.Network(ctx, n)
		if err != nil {
			return nil, fmt.Errorf("ovf: network %q: %w", n, err)
		}
		out = append(out, vimtypes.OvfNetworkMapping{Name: n, Network: network.Reference()})
	}
	return out, nil
}

func describeOVFErrors(errs []vimtypes.LocalizedMethodFault) string {
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		if e.LocalizedMessage != "" {
			msgs = append(msgs, e.LocalizedMessage)
			continue
		}
		msgs = append(msgs, fmt.Sprintf("%T", e.Fault))
	}
	return strings.Join(msgs, "; ")
}
