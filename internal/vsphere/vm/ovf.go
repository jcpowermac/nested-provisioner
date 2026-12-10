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

package vm

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	pathpkg "path"
	"sort"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/ovf/importer"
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

// DeployFromOvf converges an appliance by name from an OVF or an OVA.
//
// It uses govmomi's importer rather than hand-rolling the pipeline: an appliance
// is normally shipped as an .ova, which is a tar archive with the descriptor
// inside, and the importer is what knows how to read it, map the properties and
// upload the disks. Reading the URL as an XML document (the first version of this
// function) fails with "not well-formed (invalid token)" on every real OVA.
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

	// The importer reads the archive from a local path: its TapeArchive matches
	// entry names against the file it opens, and a remote URL there fails with
	// "file does not exist". Download once, then import from the copy.
	ovfPath, cleanup, err := fetchArchive(ctx, spec)
	if err != nil {
		return nil, false, err
	}
	defer cleanup()

	dc, err := f.Datacenter(ctx, spec.Datacenter)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: datacenter %q: %w", spec.Datacenter, err)
	}
	f.SetDatacenter(dc)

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

	imp := &importer.Importer{
		// Surface the importer's own warnings: when a network mapping is rejected it
		// only logs, and silence there becomes "Host did not have any virtual network
		// defined" from vSphere.
		Log: func(msg string) (int, error) {
			log.Printf("ovf: %s", strings.TrimSpace(msg))
			return len(msg), nil
		},
		Client:       c,
		Finder:       f,
		Datacenter:   dc,
		Datastore:    datastore,
		ResourcePool: pool,
		Folder:       folder,
		// Archive type follows the URL: appliances ship as .ova (a tar with the
		// descriptor inside), while a bare .ovf is a single XML file. Using the
		// wrong one fails with "invalid tar header" or "not well-formed".
		Archive: archiveFor(ovfPath, c),
	}

	name := spec.Name
	opts := importer.Options{
		Name:             &name,
		DiskProvisioning: "thin",
		Deployment:       spec.DeploymentOption,
		Annotation:       OwnerAnnotation + "=" + spec.Owner,
		PowerOn:          false,
		PropertyMapping:  ovfPropertyMapping(spec.Properties),
		InjectOvfEnv:     false,
		MarkAsTemplate:   false,
	}

	// The archive reader matches the name it is given against entry names *inside*
	// the archive, so an .ova must be addressed by its descriptor entry, not by the
	// path of the archive itself.
	entry, err := archiveEntry(ovfPath)
	if err != nil {
		return nil, false, err
	}

	// Map by the OVF's own network names. Guessing one ("Network 1") leaves the
	// appliance's real network unmapped, and vSphere then fails with "Host did not
	// have any virtual network defined".
	if mapping, err := ovfNetworkMappings(entry, imp.Archive, spec.Networks); err != nil {
		return nil, false, err
	} else if len(mapping) > 0 {
		opts.NetworkMapping = mapping
	}

	ref, err := imp.Import(ctx, entry, opts)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: import %q: %w", spec.Name, err)
	}

	deployed, err := f.VirtualMachine(ctx, spec.Name)
	if err != nil {
		return nil, false, fmt.Errorf("ovf: find %q after import (ref %s): %w", spec.Name, ref.Value, err)
	}

	// The import carries the annotation through, but teardown depends on it, so
	// repair it if the appliance came out unowned rather than leaving a VM nobody
	// can delete.
	if spec.Owner != "" {
		if owner, ownerErr := ownerOf(ctx, deployed); ownerErr == nil && owner != spec.Owner {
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
	}
	return deployed, true, nil
}

// fetchArchive makes the appliance readable from the local filesystem and returns
// the path to use plus a cleanup function.
func fetchArchive(ctx context.Context, spec OVFSpec) (string, func(), error) {
	cleanup := func() {}
	if !importer.IsRemotePath(spec.OVFURL) {
		return spec.OVFURL, cleanup, nil
	}

	client := spec.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Minute}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, spec.OVFURL, nil)
	if err != nil {
		return "", cleanup, fmt.Errorf("ovf: %q: %w", spec.OVFURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", cleanup, fmt.Errorf("ovf: download %q: %w", spec.OVFURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", cleanup, fmt.Errorf("ovf: download %q: status %d", spec.OVFURL, resp.StatusCode)
	}

	ext := ".ova"
	if strings.HasSuffix(strings.ToLower(strings.Split(spec.OVFURL, "?")[0]), ".ovf") {
		ext = ".ovf"
	}
	tmp, err := os.CreateTemp("", "nested-provisioner-*"+ext)
	if err != nil {
		return "", cleanup, fmt.Errorf("ovf: temp file: %w", err)
	}
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", cleanup, fmt.Errorf("ovf: write %q: %w", spec.OVFURL, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", cleanup, fmt.Errorf("ovf: close %q: %w", spec.OVFURL, err)
	}
	return tmp.Name(), func() { os.Remove(tmp.Name()) }, nil
}

// archiveEntry returns what the archive reader should be asked to open: the
// descriptor's entry name for an .ova, or the file path for a bare .ovf.
func archiveEntry(path string) (string, error) {
	if strings.HasSuffix(strings.ToLower(path), ".ovf") {
		return path, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("ovf: open archive %q: %w", path, err)
	}
	defer f.Close()

	r := tar.NewReader(f)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("ovf: read archive %q: %w", path, err)
		}
		if strings.HasSuffix(strings.ToLower(h.Name), ".ovf") {
			// The reader matches against path.Base, so the base name is enough.
			return pathpkg.Base(h.Name), nil
		}
	}
	return "", fmt.Errorf("ovf: %q contains no .ovf descriptor", path)
}

// archiveFor picks the reader for the URL's format.
func archiveFor(ovfURL string, c *vim25.Client) importer.Archive {
	opener := importer.Opener{Client: c}
	if strings.HasSuffix(strings.ToLower(strings.Split(ovfURL, "?")[0]), ".ovf") {
		return &importer.FileArchive{Path: ovfURL, Opener: opener}
	}
	return &importer.TapeArchive{Path: ovfURL, Opener: opener}
}

// ovfPropertyMapping turns vApp property values into the importer's form, in a
// stable order.
func ovfPropertyMapping(props map[string]string) []importer.Property {
	if len(props) == 0 {
		return nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]importer.Property, 0, len(keys))
	for _, k := range keys {
		out = append(out, importer.Property{Key: k, Value: props[k]})
	}
	return out
}

// ovfNetworkMappings reads the network names out of the appliance's descriptor and
// maps them onto the portgroups the caller asked for, one portgroup per OVF
// network (repeating if the caller gave fewer).
func ovfNetworkMappings(entry string, archive importer.Archive, networks []string) ([]importer.Network, error) {
	if len(networks) == 0 {
		return nil, nil
	}
	descriptor, err := importer.ReadOvf(entry, archive)
	if err != nil {
		return nil, fmt.Errorf("ovf: read descriptor %q: %w", entry, err)
	}
	envelope, err := importer.ReadEnvelope(descriptor)
	if err != nil {
		return nil, fmt.Errorf("ovf: parse descriptor %q: %w", entry, err)
	}

	if envelope.Network == nil {
		return nil, fmt.Errorf("ovf: descriptor %q declares no network, so a portgroup cannot be attached", entry)
	}
	out := make([]importer.Network, 0, len(envelope.Network.Networks))
	for i, n := range envelope.Network.Networks {
		out = append(out, importer.Network{
			Name:    n.Name,
			Network: networks[i%len(networks)],
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ovf: descriptor %q declares no network, so a portgroup cannot be attached", entry)
	}
	return out, nil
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

// AttachNetworks converges the VM's adapters onto the given portgroups. The
// Ansible attaches after deploy for the same reason (esxinested.yml:56-77): an
// appliance OVF names its network "Network 1", so mapping by name silently
// leaves the adapter disconnected.
func AttachNetworks(ctx context.Context, vmObj *object.VirtualMachine, networks []string, f *find.Finder) error {
	if len(networks) == 0 {
		return nil
	}
	spec := CloneSpec{Networks: networks}
	if owner, err := ownerOf(ctx, vmObj); err == nil && owner != "" {
		spec.Owner = owner
	}
	changes, err := nicChanges(ctx, f, spec)
	if err != nil {
		return err
	}
	// Remove adapters the OVF created but did not connect, then add ours, so a
	// re-run converges instead of stacking adapters.
	devices, err := vmObj.Device(ctx)
	if err != nil {
		return fmt.Errorf("vm: devices of %q: %w", vmObj.Name(), err)
	}
	for _, d := range devices.SelectByType((*vimtypes.VirtualEthernetCard)(nil)) {
		card, ok := d.(vimtypes.BaseVirtualDevice)
		if !ok {
			continue
		}
		changes = append(changes, &vimtypes.VirtualDeviceConfigSpec{
			Operation: vimtypes.VirtualDeviceConfigSpecOperationRemove,
			Device:    card,
		})
	}
	for _, change := range changes {
		if err := vmObj.EditDevice(ctx, change.GetVirtualDeviceConfigSpec().Device); err != nil {
			return fmt.Errorf("vm: attach network to %q: %w", vmObj.Name(), err)
		}
	}
	return nil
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
