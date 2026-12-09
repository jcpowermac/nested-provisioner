package ensure

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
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

	if dc, err := f.Datacenter(ctx, name); err == nil {
		// A datacenter is a folder subtype, so a finder can hand back a plain
		// folder under a datacenter's name. Trust the MoID type, not the lookup.
		if dc.Reference().Type != "Datacenter" {
			return false, fmt.Errorf("ensure: object %q exists and is a %s, not a datacenter", name, dc.Reference().Type)
		}
		return false, nil
	} else if !isNotFound(err) {
		return false, fmt.Errorf("ensure: look up datacenter %q: %w", name, err)
	}

	// Not a datacenter. Anything at the inventory root holding the name is a
	// collision. The lookup is absolute on purpose: a finder pinned to a
	// datacenter resolves relative paths inside it and would miss this.
	for _, path := range []string{"/" + name, name} {
		if _, err := f.Folder(ctx, path); err == nil {
			return false, fmt.Errorf("ensure: object %q exists and is not a datacenter", name)
		} else if !isNotFound(err) {
			return false, fmt.Errorf("ensure: look up %q: %w", path, err)
		}
	}

	root, err := f.Folder(ctx, "/")
	if err != nil {
		return false, fmt.Errorf("ensure: root folder: %w", err)
	}
	if _, err := root.CreateDatacenter(ctx, name); err != nil {
		return false, fmt.Errorf("ensure: create datacenter %q: %w", name, err)
	}
	return true, nil
}

// EnsureFolder converges the folder that holds the nested VMs.
func EnsureFolder(ctx context.Context, rt soap.RoundTripper, f *find.Finder, name string) (bool, error) {
	if strings.TrimSpace(name) == "" {
		return false, fmt.Errorf("ensure: folder name is required")
	}

	if folder, err := f.Folder(ctx, name); err == nil {
		if folder == nil {
			return false, fmt.Errorf("ensure: folder %q resolved to nil", name)
		}
		return false, nil
	} else if !isNotFound(err) {
		return false, fmt.Errorf("ensure: look up folder %q: %w", name, err)
	}

	parent, err := f.Folder(ctx, "/")
	if err != nil {
		return false, fmt.Errorf("ensure: root folder: %w", err)
	}
	if _, err := parent.CreateFolder(ctx, name); err != nil {
		return false, fmt.Errorf("ensure: create folder %q: %w", name, err)
	}
	return true, nil
}

// isNotFound reports whether the finder could not resolve the object.
func isNotFound(err error) bool {
	var notFound *find.NotFoundError
	var defNotFound *find.DefaultNotFoundError
	return errors.As(err, &notFound) || errors.As(err, &defNotFound)
}

// DatacenterByName returns the datacenter or a not-found error from the finder.
func DatacenterByName(ctx context.Context, f *find.Finder, name string) (*object.Datacenter, error) {
	dc, err := f.Datacenter(ctx, name)
	if err != nil {
		return nil, err
	}
	f.SetDatacenter(dc)
	return dc, nil
}
