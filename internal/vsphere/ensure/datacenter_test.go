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

// Package ensure holds the idempotent Ensure* functions: each one takes a
// desired object and converges it by name, which is what replaces a state file.
package ensure

import (
	"context"
	"strings"
	"testing"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
)

func startVCSim(t *testing.T) (*govmomi.Client, *find.Finder) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
	m.Cluster = 1
	m.Host = 2
	m.Machine = 0
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	srv := m.Service.NewServer()
	t.Cleanup(srv.Close)

	c, err := govmomi.NewClient(context.Background(), srv.URL, true)
	if err != nil {
		t.Fatalf("connect to vcsim: %v", err)
	}
	return c, find.NewFinder(c.Client, false)
}

// pinDatacenter pins the one finder a test reuses across lookups, which is safe
// because the test owns it. Production code never does this: the connection's
// Finder is shared, so each Ensure/Delete takes an isolated one from finderAt.
func pinDatacenter(t *testing.T, f *find.Finder, name string) {
	t.Helper()
	dc, err := DatacenterByName(context.Background(), f, name)
	if err != nil {
		t.Fatalf("datacenter %q: %v", name, err)
	}
	f.SetDatacenter(dc)
}

func TestEnsureDatacenterCreates(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	created, err := EnsureDatacenter(ctx, c.Client, f, "cdatacenter-nested-0")
	if err != nil {
		t.Fatalf("EnsureDatacenter: %v", err)
	}
	if !created {
		t.Fatal("EnsureDatacenter reported created=false for a missing datacenter")
	}
	if _, err := f.Datacenter(ctx, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("datacenter does not exist after create: %v", err)
	}
}

func TestEnsureDatacenterIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureDatacenter(ctx, c.Client, f, "cdatacenter-nested-0"); err != nil {
		t.Fatalf("first create: %v", err)
	}
	created, err := EnsureDatacenter(ctx, c.Client, f, "cdatacenter-nested-0")
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("second call reported created=true; ensure is not idempotent")
	}
}

func TestEnsureDatacenterCollisionIsAnError(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	// A folder with the datacenter's name is the collision case: the object
	// exists but is not what we would have created (design §5.3).
	dc, err := f.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatalf("default datacenter: %v", err)
	}
	f.SetDatacenter(dc)
	if _, err := dc.Folders(ctx); err != nil {
		t.Fatalf("folders: %v", err)
	}
	root, err := f.Folder(ctx, "/")
	if err != nil {
		t.Fatalf("root folder: %v", err)
	}
	if _, err := root.CreateFolder(ctx, "collision-dc"); err != nil {
		t.Fatalf("create colliding folder: %v", err)
	}

	created, err := EnsureDatacenter(ctx, c.Client, f, "collision-dc")
	if err == nil {
		t.Fatalf("EnsureDatacenter created=%v err=nil for a name already held by a folder; want a collision error", created)
	}
	if !strings.Contains(err.Error(), "collision-dc") {
		t.Errorf("error %q does not name the object", err)
	}
}

func TestEnsureDatacenterRejectsEmptyName(t *testing.T) {
	c, f := startVCSim(t)
	if _, err := EnsureDatacenter(context.Background(), c.Client, f, ""); err == nil {
		t.Fatal("EnsureDatacenter accepted an empty name")
	}
}

func TestEnsureFolderCreatesUnderTheDatacenter(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	pinDatacenter(t, f, "DC0")

	created, err := EnsureFolder(ctx, c.Client, f, "DC0", "nested")
	if err != nil {
		t.Fatalf("EnsureFolder: %v", err)
	}
	if !created {
		t.Fatal("EnsureFolder reported created=false for a missing folder")
	}
	// The VM folder must be under <datacenter>/vm, not the inventory root, so
	// "vm/nested" is the check against a finder pinned to DC0.
	if _, err := f.Folder(ctx, "vm/nested"); err != nil {
		t.Fatalf("folder is not under DC0/vm: %v", err)
	}
	// Placement is proven by the path: the folder resolves under vm/, and the
	// inventory root has no vm folder of its own. (govmomi's finder searches
	// recursively, so a bare-name lookup is not a placement test.)

	created, err = EnsureFolder(ctx, c.Client, f, "DC0", "nested")
	if err != nil {
		t.Fatalf("EnsureFolder second call: %v", err)
	}
	if created {
		t.Fatal("EnsureFolder is not idempotent")
	}
}

func TestEnsureFolderRequiresADatacenter(t *testing.T) {
	c, f := startVCSim(t)
	if _, err := EnsureFolder(context.Background(), c.Client, f, "", "nested"); err == nil {
		t.Fatal("EnsureFolder accepted an empty datacenter")
	}
	if _, err := EnsureFolder(context.Background(), c.Client, f, "no-such-dc", "nested"); err == nil {
		t.Fatal("EnsureFolder accepted an unknown datacenter")
	}
}
