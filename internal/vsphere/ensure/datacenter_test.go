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

func TestEnsureFolderCreatesAndFinds(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	created, err := EnsureFolder(ctx, c.Client, f, "nested")
	if err != nil {
		t.Fatalf("EnsureFolder: %v", err)
	}
	if !created {
		t.Fatal("EnsureFolder reported created=false for a missing folder")
	}
	created, err = EnsureFolder(ctx, c.Client, f, "nested")
	if err != nil {
		t.Fatalf("EnsureFolder second call: %v", err)
	}
	if created {
		t.Fatal("EnsureFolder is not idempotent")
	}
}
