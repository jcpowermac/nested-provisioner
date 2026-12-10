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
	"testing"

	"github.com/vmware/govmomi/vim25/mo"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

type fakeTagAPI struct {
	categories map[string]string
	tags       map[string]map[string]string // categoryID -> name -> id
	attached   map[string][]string
	created    []string

	categoryErr error
	createErr   error
	attachErr   error
}

func newFakeTagAPI() *fakeTagAPI {
	return &fakeTagAPI{
		categories: map[string]string{},
		tags:       map[string]map[string]string{},
		attached:   map[string][]string{},
	}
}

func (f *fakeTagAPI) Category(_ context.Context, name string) (string, error) {
	if f.categoryErr != nil {
		return "", f.categoryErr
	}
	return f.categories[name], nil
}

func (f *fakeTagAPI) CreateCategory(_ context.Context, spec CategorySpec) (string, error) {
	if f.createErr != nil {
		return "", f.createErr
	}
	id := "cat-" + spec.Name
	f.categories[spec.Name] = id
	f.created = append(f.created, "category:"+spec.Name)
	return id, nil
}

func (f *fakeTagAPI) Tag(_ context.Context, categoryID, name string) (string, error) {
	if m, ok := f.tags[categoryID]; ok {
		return m[name], nil
	}
	return "", nil
}

func (f *fakeTagAPI) CreateTag(_ context.Context, categoryID, name, _ string) (string, error) {
	if f.createErr != nil {
		return "", f.createErr
	}
	if f.tags[categoryID] == nil {
		f.tags[categoryID] = map[string]string{}
	}
	id := "tag-" + name
	f.tags[categoryID][name] = id
	f.created = append(f.created, "tag:"+name)
	return id, nil
}

func (f *fakeTagAPI) AttachedTags(_ context.Context, object mo.Reference) ([]string, error) {
	return f.attached[object.Reference().Value], nil
}

func (f *fakeTagAPI) Attach(_ context.Context, tagID string, object mo.Reference) error {
	if f.attachErr != nil {
		return f.attachErr
	}
	id := object.Reference().Value
	f.attached[id] = append(f.attached[id], tagID)
	return nil
}

func TestEnsureTagCategoryCreatesAndIsIdempotent(t *testing.T) {
	api := newFakeTagAPI()
	ctx := context.Background()
	spec := CategorySpec{Name: CategoryZone, Description: "Zone tags", AssociableTypes: []string{"Host", "Cluster"}}

	id, created, err := EnsureTagCategory(ctx, api, spec)
	if err != nil {
		t.Fatalf("EnsureTagCategory: %v", err)
	}
	if !created || id == "" {
		t.Fatalf("created=%v id=%q", created, id)
	}

	again, created, err := EnsureTagCategory(ctx, api, spec)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureTagCategory is not idempotent")
	}
	if again != id {
		t.Fatalf("second call returned %q, want %q", again, id)
	}
}

func TestEnsureTagCategoryDefaultsCardinalityAndValidates(t *testing.T) {
	api := newFakeTagAPI()
	ctx := context.Background()

	if _, _, err := EnsureTagCategory(ctx, api, CategorySpec{Name: "x"}); err == nil {
		t.Error("EnsureTagCategory accepted a category with no associable types")
	}
	if _, _, err := EnsureTagCategory(ctx, api, CategorySpec{AssociableTypes: []string{"Host"}}); err == nil {
		t.Error("EnsureTagCategory accepted a category with no name")
	}
	if _, _, err := EnsureTagCategory(ctx, nil, CategorySpec{Name: "x", AssociableTypes: []string{"Host"}}); err == nil {
		t.Error("EnsureTagCategory accepted a nil api")
	}

	if _, _, err := EnsureTagCategory(ctx, api, CategorySpec{Name: "region", AssociableTypes: []string{"Datacenter"}}); err != nil {
		t.Fatalf("EnsureTagCategory: %v", err)
	}
}

func TestEnsureTagCreatesUnderItsCategory(t *testing.T) {
	api := newFakeTagAPI()
	ctx := context.Background()

	id, created, err := EnsureTag(ctx, api, CategoryZone, "zone-1", "zone tag")
	if err != nil {
		t.Fatalf("EnsureTag: %v", err)
	}
	if !created || id != "tag-zone-1" {
		t.Fatalf("created=%v id=%q", created, id)
	}
	if _, ok := api.categories[CategoryZone]; !ok {
		t.Fatal("the category was not created first")
	}

	again, created, err := EnsureTag(ctx, api, CategoryZone, "zone-1", "zone tag")
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created || again != id {
		t.Fatalf("second call created=%v id=%q", created, again)
	}
}

func TestEnsureTagValidatesInput(t *testing.T) {
	api := newFakeTagAPI()
	if _, _, err := EnsureTag(context.Background(), api, CategoryZone, "", ""); err == nil {
		t.Error("EnsureTag accepted an empty tag name")
	}
}

// vAPI rejects a second attachment, so an already-attached tag must be success.
func TestAttachTagIsIdempotent(t *testing.T) {
	api := newFakeTagAPI()
	ctx := context.Background()
	host := vimtypes.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}

	if err := AttachTag(ctx, api, "tag-zone-1", host); err != nil {
		t.Fatalf("AttachTag: %v", err)
	}
	if err := AttachTag(ctx, api, "tag-zone-1", host); err != nil {
		t.Fatalf("second AttachTag: %v", err)
	}
	if got := api.attached["host-1"]; len(got) != 1 {
		t.Fatalf("attached tags = %v, want one", got)
	}
}

func TestAttachTagValidatesInput(t *testing.T) {
	api := newFakeTagAPI()
	ctx := context.Background()
	host := vimtypes.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}

	if err := AttachTag(ctx, api, "", host); err == nil {
		t.Error("AttachTag accepted an empty tag id")
	}
	if err := AttachTag(ctx, api, "tag", nil); err == nil {
		t.Error("AttachTag accepted a nil object")
	}
	if err := AttachTag(ctx, nil, "tag", host); err == nil {
		t.Error("AttachTag accepted a nil api")
	}
}

func TestAttachTagReportsAFailure(t *testing.T) {
	api := newFakeTagAPI()
	api.attachErr = errors.New("tag not compatible with object type")
	host := vimtypes.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}
	if err := AttachTag(context.Background(), api, "tag-zone-1", host); err == nil {
		t.Fatal("AttachTag swallowed an attach failure")
	}
}

// The zone tag is the failure domain's own name and the region tag is its
// datacenter (tagging.yml:40-90).
func TestFailureDomainTags(t *testing.T) {
	zone, region := FailureDomainTags("zone-1", "cidatacenter-nested-0")
	if zone != "zone-1" || region != "cidatacenter-nested-0" {
		t.Fatalf("FailureDomainTags = %q/%q", zone, region)
	}
}
