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

	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vapi/tags"
	"github.com/vmware/govmomi/vim25/mo"
)

// VAPITags is the real TagAPI, over govmomi's vAPI tag manager. The manager is
// created from the connection's REST client, which vsphere.Client already holds
// (and which is nil when the vCenter does not serve vAPI).
type VAPITags struct {
	manager *tags.Manager
}

// NewVAPITags returns a TagAPI for a vAPI-capable connection. A nil REST client
// means the vCenter does not serve vAPI, which is a configuration problem worth
// naming rather than a nil dereference later.
func NewVAPITags(restClient *rest.Client) (*VAPITags, error) {
	if restClient == nil {
		return nil, fmt.Errorf("ensure: vCenter does not serve vAPI, so tags are unavailable")
	}
	return &VAPITags{manager: tags.NewManager(restClient)}, nil
}

// Category returns the category id by name, or "" when it does not exist.
func (t *VAPITags) Category(ctx context.Context, name string) (string, error) {
	categories, err := t.manager.GetCategories(ctx)
	if err != nil {
		return "", fmt.Errorf("ensure: list tag categories: %w", err)
	}
	for _, category := range categories {
		if category.Name == name {
			return category.ID, nil
		}
	}
	return "", nil
}

// CreateCategory creates a category and returns its id.
func (t *VAPITags) CreateCategory(ctx context.Context, spec CategorySpec) (string, error) {
	id, err := t.manager.CreateCategory(ctx, &tags.Category{
		Name:            spec.Name,
		Description:     spec.Description,
		Cardinality:     spec.Cardinality,
		AssociableTypes: spec.AssociableTypes,
	})
	if err != nil {
		return "", fmt.Errorf("ensure: create tag category %q: %w", spec.Name, err)
	}
	return id, nil
}

// Tag returns the tag id by name inside a category, or "" when it does not exist.
func (t *VAPITags) Tag(ctx context.Context, categoryID, name string) (string, error) {
	existing, err := t.manager.GetTagsForCategory(ctx, categoryID)
	if err != nil {
		return "", fmt.Errorf("ensure: list tags for category %q: %w", categoryID, err)
	}
	for _, tag := range existing {
		if tag.Name == name {
			return tag.ID, nil
		}
	}
	return "", nil
}

// CreateTag creates a tag in a category and returns its id.
func (t *VAPITags) CreateTag(ctx context.Context, categoryID, name, description string) (string, error) {
	id, err := t.manager.CreateTag(ctx, &tags.Tag{
		CategoryID:  categoryID,
		Name:        name,
		Description: description,
	})
	if err != nil {
		return "", fmt.Errorf("ensure: create tag %q: %w", name, err)
	}
	return id, nil
}

// AttachedTags lists the tag ids attached to an object.
func (t *VAPITags) AttachedTags(ctx context.Context, object mo.Reference) ([]string, error) {
	attached, err := t.manager.GetAttachedTags(ctx, object)
	if err != nil {
		return nil, fmt.Errorf("ensure: list tags on %q: %w", object.Reference().Value, err)
	}
	ids := make([]string, 0, len(attached))
	for _, tag := range attached {
		ids = append(ids, tag.ID)
	}
	return ids, nil
}

// Attach attaches a tag to a vSphere object.
func (t *VAPITags) Attach(ctx context.Context, tagID string, object mo.Reference) error {
	if err := t.manager.AttachTag(ctx, tagID, object); err != nil {
		return fmt.Errorf("ensure: attach tag %q to %q: %w", tagID, object.Reference().Value, err)
	}
	return nil
}

var _ TagAPI = (*VAPITags)(nil)
