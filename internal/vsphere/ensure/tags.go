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
	"sort"
	"strings"

	"github.com/vmware/govmomi/vim25/mo"
)

// Tag category and tag names the installer's failure domains use
// (tagging.yml:22-90).
const (
	CategoryZone   = "openshift-zone"
	CategoryRegion = "openshift-region"
)

// TagAPI is the vAPI tag surface. It is an interface because vcsim serves no
// vAPI: the naming, idempotency and attachment logic is unit-tested with a fake,
// and the real adapter is a thin wrapper over govmomi's vapi/tags.
type TagAPI interface {
	// Category returns the category id, or "" when it does not exist.
	Category(ctx context.Context, name string) (string, error)
	// CreateCategory creates a category and returns its id.
	CreateCategory(ctx context.Context, spec CategorySpec) (string, error)
	// Tag returns the tag id inside a category, or "" when it does not exist.
	Tag(ctx context.Context, categoryID, name string) (string, error)
	// CreateTag creates a tag in a category and returns its id.
	CreateTag(ctx context.Context, categoryID, name, description string) (string, error)
	// AttachedTags lists the tag ids attached to an object.
	AttachedTags(ctx context.Context, object mo.Reference) ([]string, error)
	// Attach attaches a tag to a vSphere object.
	Attach(ctx context.Context, tagID string, object mo.Reference) error
}

// CategorySpec is one tag category.
type CategorySpec struct {
	// Name is the category name.
	Name string
	// Description is human text.
	Description string
	// Cardinality is SINGLE or MULTIPLE.
	Cardinality string
	// AssociableTypes are the vSphere types the category can tag.
	AssociableTypes []string
}

// EnsureTagCategory converges a tag category.
func EnsureTagCategory(ctx context.Context, api TagAPI, spec CategorySpec) (string, bool, error) {
	if api == nil {
		return "", false, fmt.Errorf("ensure: no tag api configured")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return "", false, fmt.Errorf("ensure: tag category name is required")
	}
	if spec.Cardinality == "" {
		spec.Cardinality = "SINGLE"
	}
	if len(spec.AssociableTypes) == 0 {
		return "", false, fmt.Errorf("ensure: tag category %q must list associable types", spec.Name)
	}

	existing, err := api.Category(ctx, spec.Name)
	if err != nil {
		return "", false, fmt.Errorf("ensure: look up tag category %q: %w", spec.Name, err)
	}
	if existing != "" {
		return existing, false, nil
	}

	id, err := api.CreateCategory(ctx, spec)
	if err != nil {
		return "", false, fmt.Errorf("ensure: create tag category %q: %w", spec.Name, err)
	}
	return id, true, nil
}

// EnsureTag converges a tag inside a category and returns its id.
func EnsureTag(ctx context.Context, api TagAPI, categoryName, name, description string) (string, bool, error) {
	if api == nil {
		return "", false, fmt.Errorf("ensure: no tag api configured")
	}
	if strings.TrimSpace(name) == "" {
		return "", false, fmt.Errorf("ensure: tag name is required")
	}

	categoryID, _, err := EnsureTagCategory(ctx, api, CategorySpec{
		Name:            categoryName,
		Description:     categoryName,
		Cardinality:     "SINGLE",
		AssociableTypes: []string{"Datacenter", "ClusterComputeResource", "HostSystem"},
	})
	if err != nil {
		return "", false, err
	}
	if categoryID == "" {
		return "", false, fmt.Errorf("ensure: category %q has no id", categoryName)
	}

	existing, err := api.Tag(ctx, categoryID, name)
	if err != nil {
		return "", false, fmt.Errorf("ensure: look up tag %q: %w", name, err)
	}
	if existing != "" {
		return existing, false, nil
	}

	id, err := api.CreateTag(ctx, categoryID, name, description)
	if err != nil {
		return "", false, fmt.Errorf("ensure: create tag %q: %w", name, err)
	}
	return id, true, nil
}

// AttachTag ensures a tag is attached to an object exactly once. Tagging twice is
// an error from vAPI, so an already-attached tag is success.
func AttachTag(ctx context.Context, api TagAPI, tagID string, object mo.Reference) error {
	if api == nil {
		return fmt.Errorf("ensure: no tag api configured")
	}
	if tagID == "" {
		return fmt.Errorf("ensure: attach needs a tag id")
	}
	if object == nil {
		return fmt.Errorf("ensure: attach needs an object")
	}
	attached, err := api.AttachedTags(ctx, object)
	if err != nil {
		return fmt.Errorf("ensure: list tags on %q: %w", object.Reference().Value, err)
	}
	for _, id := range attached {
		if id == tagID {
			return nil
		}
	}
	if err := api.Attach(ctx, tagID, object); err != nil {
		return fmt.Errorf("ensure: attach tag to %q: %w", object.Reference().Value, err)
	}
	return nil
}

// FailureDomainTags maps each failure domain to the zone and region tag names the
// installer expects: the zone is the failure domain's own name and the region is
// its datacenter (tagging.yml:40-90).
func FailureDomainTags(failureDomain, region string) (zone, regionTag string) {
	return failureDomain, region
}

// SortedTagNames is a deterministic rendering for logs and tests.
func SortedTagNames(names []string) []string {
	out := append([]string(nil), names...)
	sort.Strings(out)
	return out
}
