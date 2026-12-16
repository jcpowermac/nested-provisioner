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
	"errors"
	"fmt"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
)

// EnsureDatacenter converges a nested datacenter by name.
//
// Returns created=true only when this call made the object. An object that
// already exists under the same name is an error, not an adoption: a folder or
// a VM with a datacenter's name means something else went wrong (design §5.3).
func EnsureDatacenter(ctx context.Context, rt soap.RoundTripper, f *find.Finder, name string) (bool, error) {
	if strings.TrimSpace(name) == "" {
		return false, fmt.Errorf("ensure: datacenter name is required")
	}

	// A datacenter lives at the inventory root, so that is where a collision can
	// be. (A VM or a folder deeper in the inventory cannot collide with a
	// datacenter name: they are in a different inventory space.)
	if dc, err := f.Datacenter(ctx, name); err == nil {
		// A datacenter is a folder subtype, so a finder can hand back a plain
		// folder under a datacenter's name. Trust the MoID type, not the lookup.
		if dc.Reference().Type != "Datacenter" {
			return false, fmt.Errorf("ensure: object %q exists and is a %s, not a datacenter", name, dc.Reference().Type)
		}
		return false, nil
	} else if !IsNotFound(err) {
		return false, fmt.Errorf("ensure: look up datacenter %q: %w", name, err)
	}
	for _, candidate := range []string{"/" + name, name} {
		if _, err := f.Folder(ctx, candidate); err == nil {
			return false, fmt.Errorf("ensure: object %q exists at the inventory root and is not a datacenter", name)
		} else if !IsNotFound(err) {
			return false, fmt.Errorf("ensure: look up %q: %w", candidate, err)
		}
	}

	root, err := f.Folder(ctx, "/")
	if err != nil {
		return false, fmt.Errorf("ensure: root folder: %w", err)
	}
	if _, err := root.CreateDatacenter(ctx, name); err != nil {
		// Two controllers racing on the same name: the loser treats it as
		// success after a re-lookup, because the object now exists.
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create datacenter %q: %w", name, err)
	}
	return true, nil
}

// EnsureFolder converges the folder that holds the nested VMs, at
// <datacenter>/vm/<name> — the Ansible puts the VMs there, not at the root.
func EnsureFolder(ctx context.Context, rt soap.RoundTripper, f *find.Finder, datacenter, name string) (bool, error) {
	if strings.TrimSpace(name) == "" {
		return false, fmt.Errorf("ensure: folder name is required")
	}
	if strings.TrimSpace(datacenter) == "" {
		return false, fmt.Errorf("ensure: datacenter is required to place folder %q", name)
	}
	// The finder below is this datacenter's own, so inventory paths are relative
	// to it and the caller's finder is left alone.
	f, _, err := finderAt(ctx, rt, datacenter)
	if err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", datacenter, err)
	}
	folderPath := "vm/" + name
	if _, err := f.Folder(ctx, folderPath); err == nil {
		return false, nil
	} else if !IsNotFound(err) {
		return false, fmt.Errorf("ensure: look up folder %q: %w", folderPath, err)
	}

	parent, err := f.Folder(ctx, "vm")
	if err != nil {
		return false, fmt.Errorf("ensure: vm folder of %q: %w", datacenter, err)
	}
	if _, err := parent.CreateFolder(ctx, name); err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: create folder %q under %q/vm: %w", name, datacenter, err)
	}
	return true, nil
}

// isAlreadyExists reports a duplicate-name fault from vSphere, which is what a
// concurrent creator produces. It is gated on the error actually being a SOAP
// fault so an unrelated message containing those words cannot be swallowed.
func isAlreadyExists(err error) bool {
	if !soap.IsSoapFault(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "DuplicateName")
}

// isNotFound reports whether the finder could not resolve the object.
func IsNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}

// DatacenterByName returns the datacenter or a not-found error from the finder.
//
// It does not pin the finder it is given: the finder may be shared, and pinning
// it is a write another reconcile is racing with. A caller that needs lookups
// relative to the datacenter takes an isolated finder from finderAt.
func DatacenterByName(ctx context.Context, f *find.Finder, name string) (*object.Datacenter, error) {
	return f.Datacenter(ctx, name)
}

// finderAt returns a finder of its own pinned to datacenter, plus the datacenter
// itself for the calls that need the object rather than a lookup.
//
// A fresh Finder, not the caller's: the finders handed in here are typically the
// connection's shared one, and SetDatacenter on it races every other reconcile
// using that connection. So the caller's finder is deliberately not consulted,
// and since govmomi exposes no client from a Finder, the round tripper comes
// along to build the new one.
func finderAt(ctx context.Context, rt soap.RoundTripper, datacenter string) (*find.Finder, *object.Datacenter, error) {
	client, ok := rt.(*vim25.Client)
	if !ok {
		return nil, nil, fmt.Errorf("ensure: a vim25 client is required to scope a finder, got %T", rt)
	}
	pinned := find.NewFinder(client, true)
	dc, err := DatacenterByName(ctx, pinned, datacenter)
	if err != nil {
		return nil, nil, err
	}
	pinned.SetDatacenter(dc)
	return pinned, dc, nil
}
