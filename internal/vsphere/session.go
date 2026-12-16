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

// Package vsphere owns the connection to the hosting vCenter: one client, one
// finder, keepalive and a logout path.
package vsphere

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
)

// keepaliveInterval is well under vCenter's default 30 minute session idle
// timeout, so a long OVF deploy never loses its session.
const keepaliveInterval = 5 * time.Minute

// Config is everything needed to talk to a vCenter.
type Config struct {
	// URL is the SDK endpoint, e.g. https://vcenter/sdk.
	URL string
	// Username and Password are the vCenter credentials.
	Username string
	Password string
	// Insecure skips TLS verification. The hosting vCenters use self-signed
	// certificates, so this is the normal case in CI.
	Insecure bool
}

// Client is a vCenter connection with a finder attached.
type Client struct {
	*vim25.Client
	// SessionManager logs the session in and out.
	SessionManager *session.Manager
	// REST is the vAPI client, used for tags and content library (M3). It is
	// nil when the vCenter does not serve vAPI, which must not block the VM
	// path: the reason is kept in RESTErr so a phase that needs it can say why.
	REST *rest.Client
	// RESTErr is why REST is nil, if it is.
	RESTErr error

	finder *find.Finder
}

// Finder is the cached inventory finder for this connection. It is read-only: it
// is shared by every reconcile using this client, so it must not be pinned to a
// datacenter. Pinning is a write, and two reconciles doing it at once is a data
// race with a lookup in the other's datacenter. Anything that looks an object up
// by name takes its own finder from FinderAt.
func (c *Client) Finder() *find.Finder {
	return c.finder
}

// FinderAt returns a finder of its own pinned to one datacenter. Each call gets
// a new Finder, so two reconciles can work in different datacenters at the same
// time; without a datacenter, a name lookup fails with "please specify a
// datacenter".
func (c *Client) FinderAt(ctx context.Context, datacenter string) (*find.Finder, error) {
	if strings.TrimSpace(datacenter) == "" {
		return nil, fmt.Errorf("vsphere: a datacenter is required to look objects up by name")
	}
	f := find.NewFinder(c.Client, true)
	dc, err := f.Datacenter(ctx, datacenter)
	if err != nil {
		return nil, fmt.Errorf("vsphere: datacenter %q: %w", datacenter, err)
	}
	f.SetDatacenter(dc)
	return f, nil
}

// New connects and logs in. The caller must Logout.
//
// shortcut: one connection per caller, no cache. Nothing opens a client yet, so
// nothing leaks; the first phase that needs one must add a per-vCenter cache
// with TTL and Logout on error, or every reconcile leaves a vCenter session and
// a keepalive goroutine behind (design §14.2, §14.10). Upgrade: M1.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("vsphere: URL is required")
	}
	u, err := soap.ParseURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("vsphere: parse URL %q: %w", cfg.URL, err)
	}
	u.User = url.UserPassword(cfg.Username, cfg.Password)

	soapClient := soap.NewClient(u, cfg.Insecure)
	vimClient, err := vim25.NewClient(ctx, soapClient)
	if err != nil {
		return nil, fmt.Errorf("vsphere: new client for %q: %w", cfg.URL, err)
	}

	c := &govmomi.Client{
		Client:         vimClient,
		SessionManager: session.NewManager(vimClient),
	}

	// Install keepalive *before* logging in: the handler starts on Login and
	// stops on Logout, so a 20-40 minute OVF deploy never loses its session (§14).
	vimClient.RoundTripper = keepalive.NewHandlerSOAP(vimClient.RoundTripper, keepaliveInterval, nil)

	if err := c.SessionManager.Login(ctx, u.User); err != nil {
		return nil, fmt.Errorf("vsphere: login to %q as %q: %w", cfg.URL, cfg.Username, err)
	}

	restClient := rest.NewClient(vimClient)
	var restErr error
	if err := restClient.Login(ctx, u.User); err != nil {
		// vAPI is optional until M3 (tags, content library). Record why rather
		// than failing the whole connection: vcsim has no vAPI, and a real
		// vCenter with vAPI disabled still deploys VMs.
		restErr = fmt.Errorf("vsphere: rest login to %q: %w", cfg.URL, err)
		restClient = nil
	}

	finder := find.NewFinder(vimClient, true)
	return &Client{Client: vimClient, SessionManager: c.SessionManager, REST: restClient, RESTErr: restErr, finder: finder}, nil
}

// Authenticated reports whether the API accepts our session. It is the cheapest
// proof that the appliance finished configuring itself, as opposed to merely
// listening on 443.
func (c *Client) Authenticated(ctx context.Context) error {
	if c == nil || c.SessionManager == nil {
		return fmt.Errorf("vsphere: no session")
	}
	if _, err := c.SessionManager.UserSession(ctx); err != nil {
		return fmt.Errorf("vsphere: session check: %w", err)
	}
	return nil
}

// Logout ends the session and stops keepalive. Safe to call twice.
func (c *Client) Logout(ctx context.Context) {
	if c == nil {
		return
	}
	_ = c.SessionManager.Logout(ctx)
	if c.REST != nil {
		_ = c.REST.Logout(ctx)
	}
}

// FromEnv reads the environment contract the CI step already sets, and names
// the missing variable if one is absent (design §5.3 input contract).
func FromEnv() (Config, error) {
	cfg := Config{
		URL:      os.Getenv("GOVC_URL"),
		Username: os.Getenv("GOVC_USERNAME"),
		Password: os.Getenv("GOVC_PASSWORD"),
		Insecure: true,
	}
	var missing []string
	if strings.TrimSpace(cfg.URL) == "" {
		missing = append(missing, "GOVC_URL")
	}
	if strings.TrimSpace(cfg.Username) == "" {
		missing = append(missing, "GOVC_USERNAME")
	}
	if strings.TrimSpace(cfg.Password) == "" {
		missing = append(missing, "GOVC_PASSWORD")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("vsphere: missing environment variables: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}
