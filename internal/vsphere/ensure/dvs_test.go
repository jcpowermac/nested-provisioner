package ensure

import (
	"context"
	"testing"
)

func TestEnsureDvsCreatesWithJumboFrames(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	created, err := EnsureDvs(ctx, c.Client, f, DVSSpec{
		Datacenter: "DC0", Name: "dvSwitch-nested-cidatacenter-nested-0", MTU: 9000, Version: "6.6.0",
	})
	if err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	if !created {
		t.Fatal("EnsureDvs reported created=false for a missing switch")
	}
	if _, err := f.Network(ctx, "dvSwitch-nested-cidatacenter-nested-0"); err != nil {
		t.Fatalf("switch not found after create: %v", err)
	}
}

func TestEnsureDvsIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	spec := DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0", MTU: 9000}

	if _, err := EnsureDvs(ctx, c.Client, f, spec); err != nil {
		t.Fatalf("first create: %v", err)
	}
	created, err := EnsureDvs(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureDvs is not idempotent")
	}
}

func TestEnsureDvsDefaultsMTUAndUplinks(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dv-default"}); err != nil {
		t.Fatalf("EnsureDvs with defaults: %v", err)
	}
}

func TestEnsureDvsValidatesInput(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	cases := map[string]DVSSpec{
		"name":       {Datacenter: "DC0"},
		"datacenter": {Name: "dvs"},
		"mtu low":    {Datacenter: "DC0", Name: "dvs", MTU: 100},
		"mtu high":   {Datacenter: "DC0", Name: "dvs", MTU: 9001},
	}
	for name, spec := range cases {
		if _, err := EnsureDvs(ctx, c.Client, f, spec); err == nil {
			t.Errorf("EnsureDvs accepted a spec with a bad %s", name)
		}
	}
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "nope", Name: "dvs"}); err == nil {
		t.Error("EnsureDvs accepted an unknown datacenter")
	}
}

func TestEnsureDvsPortGroupCreates(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0", MTU: 9000}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	created, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{
		Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "nested-pg", VLAN: 0, Ports: 120,
	})
	if err != nil {
		t.Fatalf("EnsureDvsPortGroup: %v", err)
	}
	if !created {
		t.Fatal("EnsureDvsPortGroup reported created=false")
	}
	if _, err := f.Network(ctx, "nested-pg"); err != nil {
		t.Fatalf("portgroup not found after create: %v", err)
	}
}

// A name already used by a standard portgroup is a collision, not something to
// adopt: the switch and the host network are different objects.
func TestEnsureDvsPortGroupRefusesANameCollision(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0"}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	// The stock model has a "VM Network" standard network.
	_, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{
		Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "VM Network",
	})
	if err == nil {
		t.Fatal("EnsureDvsPortGroup adopted a standard portgroup with the same name")
	}
}

func TestEnsureDvsPortGroupIsIdempotent(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()
	if _, err := EnsureDvs(ctx, c.Client, f, DVSSpec{Datacenter: "DC0", Name: "dvSwitch-nested-0"}); err != nil {
		t.Fatalf("EnsureDvs: %v", err)
	}
	spec := PortGroupSpec{Datacenter: "DC0", Switch: "dvSwitch-nested-0", Name: "pg-1"}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, spec); err != nil {
		t.Fatalf("first create: %v", err)
	}
	created, err := EnsureDvsPortGroup(ctx, c.Client, f, spec)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if created {
		t.Fatal("EnsureDvsPortGroup is not idempotent")
	}
}

func TestEnsureDvsPortGroupValidatesInput(t *testing.T) {
	c, f := startVCSim(t)
	ctx := context.Background()

	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Switch: "s"}); err == nil {
		t.Error("EnsureDvsPortGroup accepted a missing name")
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Name: "p"}); err == nil {
		t.Error("EnsureDvsPortGroup accepted a missing switch")
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Name: "p", Switch: "s", VLAN: 5000}); err == nil {
		t.Error("EnsureDvsPortGroup accepted an out-of-range VLAN")
	}
	if _, err := EnsureDvsPortGroup(ctx, c.Client, f, PortGroupSpec{Datacenter: "DC0", Name: "p", Switch: "missing"}); err == nil {
		t.Error("EnsureDvsPortGroup accepted a missing switch")
	}
}
