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
	"crypto/sha1"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	vimtypes "github.com/vmware/govmomi/vim25/types"
)

// HostSpec is one nested ESXi host to add to the nested inventory.
type HostSpec struct {
	// Datacenter and Cluster place the host. An empty Cluster means a standalone
	// host, which is what a host-group failure domain with one host becomes.
	Datacenter string
	Cluster    string
	// Address is the nested ESXi host's management address: the ESXi VM's guest
	// IP. The Ansible added hosts by IP (addhosts_vcenter.yml:98-113).
	Address string
	// Username and Password are the nested ESXi credentials; the Ansible used
	// administrator@vsphere.local against the nested vCenter, and root against
	// the host itself.
	Username string
	Password string
	// Name is the inventory name when the host is added standalone. Empty uses
	// the address, which is what vCenter does.
	Name string
}

// EnsureHost adds a nested ESXi host to a cluster, or as a standalone host when
// no cluster is given.
//
// This operation mutates the hosting infrastructure, so it validates its inputs
// before touching anything: an empty address would be interpreted by vSphere as
// "add the local host", which is never what CI wants.
func EnsureHost(ctx context.Context, rt soap.RoundTripper, f *find.Finder, spec HostSpec) (bool, error) {
	if strings.TrimSpace(spec.Address) == "" {
		return false, fmt.Errorf("ensure: host address is required")
	}
	if strings.TrimSpace(spec.Datacenter) == "" {
		return false, fmt.Errorf("ensure: datacenter is required for host %q", spec.Address)
	}
	if strings.TrimSpace(spec.Username) == "" || spec.Password == "" {
		return false, fmt.Errorf("ensure: credentials are required for host %q", spec.Address)
	}

	name := spec.Name
	if name == "" {
		name = spec.Address
	}

	f, dc, err := finderAt(ctx, rt, spec.Datacenter)
	if err != nil {
		return false, fmt.Errorf("ensure: datacenter %q: %w", spec.Datacenter, err)
	}

	// Already a host? Then there is nothing to add, whoever added it.
	// Already a host? Then there is nothing to add, whichever cluster it is in.
	// But a host that is still connecting is not usable by the next step, and a
	// nested ESXi takes minutes: report that as transient rather than letting the
	// datastore step fail against a disconnected host.
	if existing, err := f.HostSystem(ctx, spec.Address); err == nil {
		connected, err := HostConnected(ctx, existing)
		if err != nil {
			return false, err
		}
		if !connected {
			return false, fmt.Errorf("%w: host %q", ErrNotReady, spec.Address)
		}
		return false, nil
	} else if !IsNotFound(err) {
		return false, fmt.Errorf("ensure: look up host %q: %w", spec.Address, err)
	}

	// vCenter refuses to add a host whose certificate it cannot verify
	// ("Authenticity of the host's SSL certificate is not verified"), so the
	// thumbprint has to be pinned. It is read from the host rather than trusted
	// blindly: that is what makes the pin meaningful.
	thumbprint, err := hostThumbprint(ctx, spec.Address)
	if err != nil {
		return false, fmt.Errorf("ensure: read the SSL thumbprint of host %q: %w", spec.Address, err)
	}
	connection := vimtypes.HostConnectSpec{
		HostName:      spec.Address,
		UserName:      spec.Username,
		Password:      spec.Password,
		SslThumbprint: thumbprint,
		Force:         true,
	}

	if spec.Cluster != "" {
		cluster, err := f.ClusterComputeResource(ctx, spec.Cluster)
		if err != nil {
			return false, fmt.Errorf("ensure: cluster %q: %w", spec.Cluster, err)
		}
		task, err := cluster.AddHost(ctx, connection, true, nil, nil)
		if err != nil {
			if isAlreadyExists(err) {
				return false, nil
			}
			return false, fmt.Errorf("ensure: add host %q to %q: %w", spec.Address, spec.Cluster, err)
		}
		// Deliberately not waited on: connecting an ESXi host takes minutes, and a
		// reconcile must not block (AGENTS.md). The task completes in the
		// background; the next pass sees the host and gates on its connection
		// state, which is the real readiness signal.
		_ = task
		return true, nil
	}

	folders, err := dc.Folders(ctx)
	if err != nil {
		return false, fmt.Errorf("ensure: folders of %q: %w", spec.Datacenter, err)
	}
	task, err := folders.HostFolder.AddStandaloneHost(ctx, connection, true, nil, nil)
	if err != nil {
		if isAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("ensure: add standalone host %q: %w", spec.Address, err)
	}
	_ = task // see above: connecting is asynchronous and the gate handles it
	return true, nil
}

// ErrNotReady means the object exists but is not usable yet. Phases treat it as
// a requeue, never as a failure.
var ErrNotReady = errors.New("ensure: object is not ready yet")

// HostConnected reports whether a host has finished connecting.
func HostConnected(ctx context.Context, host *object.HostSystem) (bool, error) {
	var props mo.HostSystem
	if err := host.Properties(ctx, host.Reference(), []string{"runtime.connectionState"}, &props); err != nil {
		return false, fmt.Errorf("ensure: connection state of %q: %w", host.Name(), err)
	}
	return props.Runtime.ConnectionState == vimtypes.HostSystemConnectionStateConnected, nil
}

// HostSystemOf resolves a host by address, for callers that need its datastore
// system or its network devices.
func HostSystemOf(ctx context.Context, f *find.Finder, address string) (*object.HostSystem, error) {
	host, err := f.HostSystem(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("ensure: host %q: %w", address, err)
	}
	return host, nil
}

// hostThumbprint is the SHA-1 fingerprint of the host's certificate, in the form
// vCenter's HostConnectSpec takes.
func hostThumbprint(ctx context.Context, address string) (string, error) {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	return tlsThumbprint(ctx, net.JoinHostPort(host, "443"))
}

// tlsThumbprint connects and fingerprints whatever certificate the peer presents.
// Skipping verification is the point: the fingerprint is the pin vCenter will
// check, so no trust exists until it is passed on.
func tlsThumbprint(ctx context.Context, hostPort string) (string, error) {
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	// DialContext, and a deadline around the whole exchange, because the handshake
	// is the part that hangs: a peer that accepts the TCP connection and then says
	// nothing leaves tls.DialWithDialer blocked forever, and a reconcile with it.
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	//nolint:gosec // the peer is not trusted yet; this call establishes the pin.
	conn, err := (&tls.Dialer{NetDialer: dialer, Config: &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
	}}).DialContext(dialCtx, "tcp", hostPort)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return "", fmt.Errorf("no TLS connection to %s: %T", hostPort, conn)
	}
	certs := tlsConn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", fmt.Errorf("no peer certificate from %s", hostPort)
	}
	// vCenter rejects the compact form ("spec.sslThumbprint" is not correct) and
	// takes the colon-separated one it also displays in its UI.
	sum := sha1.Sum(certs[0].Raw)
	pairs := make([]string, 0, len(sum))
	for _, b := range sum {
		pairs = append(pairs, strings.ToUpper(hex.EncodeToString([]byte{b})))
	}
	return strings.Join(pairs, ":"), nil
}
