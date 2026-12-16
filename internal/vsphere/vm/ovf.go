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
	"net/http"
	"os"
	pathpkg "path"
	"sort"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/ovf"
	"github.com/vmware/govmomi/ovf/importer"
	"github.com/vmware/govmomi/vim25"
	vimtypes "github.com/vmware/govmomi/vim25/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// fetchTimeout bounds downloading the appliance. It is generous on purpose: the
// vCenter OVA is 8.4GB, which is around half an hour at the build farm's ~5MB/s,
// and a short timeout here fails a deploy that was going to work.
const fetchTimeout = 2 * time.Hour

// maxConcurrentOVFDownloads bounds how many remote appliances are on disk at once.
// A download occupies /tmp until its temp file is removed, which is after the
// import, and the vCenter OVA is 8.4GB against a 30GiB emptyDir: four at once
// (--max-concurrent-reconciles=8, four hosts per environment) evicts the pod. Two
// is 16.8GB, inside the limit.
const maxConcurrentOVFDownloads = 2

// ovfDownloadSem holds one slot per remote download in flight, its temp file
// included. A variable so a test can observe the bound.
var ovfDownloadSem = make(chan struct{}, maxConcurrentOVFDownloads)

// acquireOVFDownloadSlot takes a download slot, or gives up when the context ends:
// a cancelled reconcile must not sit here waiting for someone else's import.
func acquireOVFDownloadSlot(ctx context.Context) (func(), error) {
	select {
	case ovfDownloadSem <- struct{}{}:
		return func() { <-ovfDownloadSem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("ovf: waiting for a free download slot: %w", ctx.Err())
	}
}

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
	// Lease is the Lease the environment was handed, written beside the owner as
	// provenance only (design §13.3).
	Lease string
	// JobNamespace is the ci-op namespace the environment belongs to, written so
	// the GC sweep can prove that namespace is gone (design §14.6).
	JobNamespace string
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
//
// The finder argument is ignored: this function makes its own, pinned to
// spec.Datacenter, because pinning one shared with other reconciles is a data race
// with their lookups, and an unpinned one cannot look a VM up by name at all.
func DeployFromOvf(ctx context.Context, c *vim25.Client, _ *find.Finder, spec OVFSpec) (*object.VirtualMachine, bool, error) {
	// The manager's logger, not stdlib log: one format, and level-filterable.
	log := logf.FromContext(ctx).WithName("ovf")

	if strings.TrimSpace(spec.Name) == "" {
		return nil, false, fmt.Errorf("ovf: name is required")
	}
	if strings.TrimSpace(spec.OVFURL) == "" {
		return nil, false, fmt.Errorf("ovf: ovfURL is required for %q", spec.Name)
	}

	f := find.NewFinder(c, true)
	var dc *object.Datacenter
	var err error
	if strings.TrimSpace(spec.Datacenter) == "" {
		dc, err = f.DefaultDatacenter(ctx)
	} else {
		dc, err = f.Datacenter(ctx, spec.Datacenter)
	}
	if err != nil {
		return nil, false, fmt.Errorf("ovf: datacenter for %q: %w", spec.Name, err)
	}
	f.SetDatacenter(dc)

	if existing, err := f.VirtualMachine(ctx, spec.Name); err == nil {
		if err := adoptExisting(ctx, existing, spec.Owner, spec.Lease, spec.JobNamespace); err != nil {
			return nil, false, fmt.Errorf("ovf: %w", err)
		}
		// A deploy that finished the import but died before its properties were
		// applied leaves an appliance that boots unconfigured, so a retry has to
		// finish the job rather than report the VM as done. Re-applying is
		// idempotent, and only done while it is off: vSphere can reject vApp edits
		// on a running VM.
		state, err := existing.PowerState(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("ovf: power state of existing %q: %w", spec.Name, err)
		}
		if state == vimtypes.VirtualMachinePowerStatePoweredOff {
			if err := SetVAppProperties(ctx, existing, spec.Properties); err != nil {
				return nil, false, err
			}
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

	progress := Progress{Log: log}
	imp := &importer.Importer{
		// Surface the importer's own warnings: when a network mapping is rejected it
		// only logs, and silence there becomes "Host did not have any virtual network
		// defined" from vSphere. Its upload progress arrives here too, every ~100ms,
		// and is throttled to one line per 5% or 30s.
		Log: func(msg string) (int, error) {
			importerProgress(&progress, msg)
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
	var vappProps map[string]string
	opts := importer.Options{
		Name:             &name,
		DiskProvisioning: "thin",
		Deployment:       spec.DeploymentOption,
		Annotation:       annotations(spec.Owner, spec.Lease, spec.JobNamespace),
		PowerOn:          false,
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
	envelope, err := ovfEnvelope(entry, imp.Archive)
	if err != nil {
		return nil, false, err
	}

	// Only properties the appliance declares as user configurable may travel as
	// OVF properties; the rest are rejected at import time with "Property X is not
	// user configurable" (the VCSA marks almost all of its guestinfo.* that way).
	// Everything else is set on the deployed VM instead, which is also what the
	// Ansible does (nested-ova-ansible/vcnested.yml:72-98). Assigned
	// unconditionally: an appliance whose properties are all non-configurable must
	// send none of them here, not all of them.
	opts.PropertyMapping, vappProps, err = ovfProperties(envelope, spec.Properties)
	if err != nil {
		return nil, false, err
	}

	// Map by the OVF's own network names. Guessing one ("Network 1") leaves the
	// appliance's real network unmapped, and vSphere then fails with "Host did not
	// have any virtual network defined".
	if mapping, err := ovfNetworkMappings(envelope, spec.Networks); err != nil {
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

	// Before power-on, which is when the appliance reads them.
	if err := SetVAppProperties(ctx, deployed, vappProps); err != nil {
		return nil, false, err
	}

	// The import carries the annotations through, but teardown and the sweep
	// depend on them, so repair them if the appliance came out unowned rather
	// than leaving a VM nobody can delete.
	if err := adoptExisting(ctx, deployed, spec.Owner, spec.Lease, spec.JobNamespace); err != nil {
		return nil, false, fmt.Errorf("ovf: %w", err)
	}
	return deployed, true, nil
}

// fetchArchive makes the appliance readable from the local filesystem and returns
// the path to use plus a cleanup function.
func fetchArchive(ctx context.Context, spec OVFSpec) (string, func(), error) {
	noop := func() {}
	if !importer.IsRemotePath(spec.OVFURL) {
		return spec.OVFURL, noop, nil
	}

	release, err := acquireOVFDownloadSlot(ctx)
	if err != nil {
		return "", noop, err
	}
	path, err := downloadArchive(ctx, spec)
	if err != nil {
		release()
		return "", noop, err
	}
	// The slot is held until the temp file is gone, not until the download ends:
	// the file is what occupies /tmp while the import reads it.
	return path, func() {
		os.Remove(path)
		release()
	}, nil
}

// downloadArchive copies a remote appliance into a temp file and returns its path.
func downloadArchive(ctx context.Context, spec OVFSpec) (string, error) {
	client := spec.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, spec.OVFURL, nil)
	if err != nil {
		return "", fmt.Errorf("ovf: %q: %w", spec.OVFURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("ovf: download %q: %w", spec.OVFURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ovf: download %q: status %d", spec.OVFURL, resp.StatusCode)
	}

	ext := ".ova"
	if strings.HasSuffix(strings.ToLower(strings.Split(spec.OVFURL, "?")[0]), ".ovf") {
		ext = ".ovf"
	}
	tmp, err := os.CreateTemp("", "nested-provisioner-*"+ext)
	if err != nil {
		return "", fmt.Errorf("ovf: temp file: %w", err)
	}
	// Nothing used to be logged for the whole of this: half an hour of silence
	// for the appliance, which reads exactly like a hang.
	progress := Progress{Log: logf.FromContext(ctx).WithName("ovf")}
	if _, err := io.Copy(tmp, &progressReader{
		r:     resp.Body,
		prog:  &progress,
		name:  "download " + pathpkg.Base(strings.Split(spec.OVFURL, "?")[0]),
		total: resp.ContentLength,
	}); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("ovf: write %q: %w", spec.OVFURL, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("ovf: close %q: %w", spec.OVFURL, err)
	}
	return tmp.Name(), nil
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

// ovfEnvelope reads and parses the appliance's descriptor.
func ovfEnvelope(entry string, archive importer.Archive) (*ovf.Envelope, error) {
	descriptor, err := importer.ReadOvf(entry, archive)
	if err != nil {
		return nil, fmt.Errorf("ovf: read descriptor %q: %w", entry, err)
	}
	envelope, err := importer.ReadEnvelope(descriptor)
	if err != nil {
		return nil, fmt.Errorf("ovf: parse descriptor %q: %w", entry, err)
	}
	return envelope, nil
}

// ovfProperties splits what the caller wants to set into the values the OVF
// property mapping may carry and the values that have to be written to the VM's
// vApp config afterwards. A property the appliance does not declare cannot go in
// the mapping either, so it is left to the vApp edit, which skips what the VM does
// not have: an appliance version that dropped a property must not fail the deploy.
func ovfProperties(envelope *ovf.Envelope, props map[string]string) ([]importer.Property, map[string]string, error) {
	if len(props) == 0 {
		return nil, nil, nil
	}
	declared := make(map[string]*bool)
	if envelope.VirtualSystem != nil {
		for _, product := range envelope.VirtualSystem.Product {
			for _, property := range product.Property {
				declared[property.Key] = property.UserConfigurable
			}
		}
	}

	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var ovfProps []importer.Property
	vappProps := make(map[string]string)
	for _, k := range keys {
		userConfigurable, ok := declared[k]
		if ok && userConfigurable != nil && *userConfigurable {
			ovfProps = append(ovfProps, importer.Property{Key: k, Value: props[k]})
			continue
		}
		vappProps[k] = props[k]
	}
	return ovfProps, vappProps, nil
}

// ovfNetworkMappings reads the network names out of the appliance's descriptor and
// maps them onto the portgroups the caller asked for, one portgroup per OVF
// network (repeating if the caller gave fewer).
func ovfNetworkMappings(envelope *ovf.Envelope, networks []string) ([]importer.Network, error) {
	if len(networks) == 0 {
		return nil, nil
	}
	if envelope.Network == nil {
		return nil, fmt.Errorf("ovf: the descriptor declares no network, so a portgroup cannot be attached")
	}
	out := make([]importer.Network, 0, len(envelope.Network.Networks))
	for i, n := range envelope.Network.Networks {
		out = append(out, importer.Network{
			Name:    n.Name,
			Network: networks[i%len(networks)],
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ovf: the descriptor declares no network, so a portgroup cannot be attached")
	}
	return out, nil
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
