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

// Package preflight proves the inputs of a run before anything expensive starts:
// both OVAs answer, the hosting vCenter answers and authenticates, and the
// objects spec.deploymentTarget names exist in it. Every check carries its own
// bounded
// budget and its own name in status, so an environment that cannot proceed says
// what stopped it instead of sitting at "converging" (design §5.6, §5.7, §14.4,
// §14.5).
package preflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere/ensure"
)

const (
	// retryInterval is how soon a check that can clear on its own is retried.
	retryInterval = 30 * time.Second
	// probeBudget bounds one OVA probe. The OVA host is on the CI network, so a
	// request that takes longer than this is not going to succeed, and two URLs
	// plus a connect are a handful of seconds — never the minutes a stuck
	// "converging" used to take. It is the budget for HEAD *and* its fallback
	// together, so the fallback cannot double the check's worst case.
	probeBudget = 15 * time.Second
	// vsphereBudget bounds the vCenter checks together: connect, authenticate,
	// and the target's four lookups. A vCenter that cannot answer in this is down.
	vsphereBudget = 30 * time.Second
)

// Reasons for the checks. Status publishes them as "preflight/<Reason>", so a
// human reading `oc get nestedenv` sees which check is running or which failed.
const (
	ReasonOVFUnreachable     = "OVFUnreachable"
	ReasonOVFNotFound        = "OVFNotFound"
	ReasonVCenterUnreachable = "VCenterUnreachable"
	// ReasonCredentialsMissing is terminal: the Secret exists but holds no pair for
	// spec.deploymentTarget.server, which waiting cannot change.
	ReasonCredentialsMissing = "CredentialsMissing"
	ReasonDatacenterMissing  = "DatacenterMissing"
	ReasonClusterMissing     = "ClusterMissing"
	ReasonDatastoreMissing   = "DatastoreMissing"
	ReasonNetworkMissing     = "NetworkMissing"
)

// Phase runs the checks. It creates nothing, so Delete is a no-op.
type Phase struct {
	client *http.Client
	kube   client.Client
	cache  *vsphere.Cache
	// budget is one OVA probe's share of time.
	budget time.Duration
}

// New returns the preflight phase. A nil HTTP client gets one bounded by the
// probe budget; kube and cache are what resolve the credentials and reach the
// hosting vCenter.
func New(httpClient *http.Client, kube client.Client, cache *vsphere.Cache) *Phase {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: probeBudget}
	}
	return &Phase{client: httpClient, kube: kube, cache: cache, budget: probeBudget}
}

// Name is the condition reason prefix CI sees.
func (p *Phase) Name() string { return "preflight" }

// Reconcile runs the checks in order and stops at the first that does not pass:
// a bad OVA URL must not be followed by a slower failure in vCenter. It makes a
// few RPCs and no mutations, so it is safe to run on every pass.
func (p *Phase) Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, _ *platform.Topology) (controller.Result, error) {
	checks := []struct {
		name string
		fn   func(context.Context, *v1alpha1.NestedEnvironment) error
	}{
		{"ovfUrls", p.checkOVFs},
		{"hosting", p.checkHosting},
	}
	for _, check := range checks {
		done := controller.Step(ctx, p.Name(), check.name, "")
		err := check.fn(ctx, env)
		done(err)
		if err != nil {
			return report(err)
		}
	}
	return controller.Result{Done: true}, nil
}

// failure is a check that did not pass, carrying what status publishes. A check
// failure therefore cannot decay into a bare "converging".
type failure struct {
	reason  string
	message string
	// transient is a condition that can clear on its own: an OVA host briefly
	// down, a credentials Secret not created yet. It stays Ready=False with a named reason
	// rather than Degraded, so a blip does not read as a broken environment.
	transient bool
}

func (f *failure) Error() string { return f.message }

// report turns a failed check into what the reconciler publishes.
func report(err error) (controller.Result, error) {
	var f *failure
	if !errors.As(err, &f) {
		return controller.Result{}, err
	}
	res := controller.Result{Reason: f.reason, Message: f.message}
	if f.transient {
		res.RequeueAfter = retryInterval
		return res, nil
	}
	return res, f
}

// checkOVFs proves both OVFs answer. A misnamed URL is a two-second failure
// here instead of a twenty-minute one inside the clone (design §14.4).
func (p *Phase) checkOVFs(ctx context.Context, env *v1alpha1.NestedEnvironment) error {
	sources := []struct {
		field string
		url   string
	}{
		{"media.esxi.ovfURL", env.Spec.Media.ESXi.OVFURL},
		{"media.vcenter.ovfURL", env.Spec.Media.VCenter.OVFURL},
	}

	for _, src := range sources {
		status, err := p.probe(ctx, src.url)
		switch {
		case err != nil:
			// DNS, refused, TLS, or the budget above: the host may come back.
			return &failure{
				reason:    ReasonOVFUnreachable,
				transient: true,
				message:   fmt.Sprintf("preflight: %s %s: %v", src.field, src.url, err),
			}
		case status >= 400 && status < 500:
			// Waiting does not fix a misnamed OVF, so this is not transient.
			return &failure{
				reason:  ReasonOVFNotFound,
				message: fmt.Sprintf("preflight: %s %s returned %d", src.field, src.url, status),
			}
		case status >= 500:
			return &failure{
				reason:    ReasonOVFUnreachable,
				transient: true,
				message:   fmt.Sprintf("preflight: %s %s returned %d", src.field, src.url, status),
			}
		}
	}
	return nil
}

// probe asks the OVA host for the URL and reports its status, reading at most
// one byte: the ESXi appliance is 864 MB.
//
// HEAD first, because it is the cheap answer. A HEAD that fails proves nothing on
// its own: the CI OVA host serves twelve gigabytes of GET from the same URL while
// a HEAD to it never answers at all, so a preflight that only trusted HEAD called
// a working host unreachable. A HEAD that errors, 5xxes, or answers 405/501 falls
// back to a one-byte ranged GET, and only a GET that fails too is OVFUnreachable.
// An answer about the object itself (200, 404, 403) ends it there: a misnamed URL
// is not fixed by asking again with another method.
//
// HEAD gets half the budget, so a host that ignores it still leaves time for the
// GET that proves it works.
func (p *Phase) probe(ctx context.Context, url string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, p.budget)
	defer cancel()

	headCtx, headCancel := context.WithTimeout(ctx, p.budget/2)
	defer headCancel()

	status, err := p.request(headCtx, http.MethodHead, url, nil)
	if err == nil && status < 500 && status != http.StatusMethodNotAllowed && status != http.StatusNotImplemented {
		// An answer that says something about the object: 200 proves it, 404
		// means the URL is wrong, and a GET would only repeat either.
		return status, nil
	}

	// Ranged, so the host answers with one byte and not with the appliance.
	rangeStatus, rangeErr := p.request(ctx, http.MethodGet, url, http.Header{"Range": []string{"bytes=0-0"}})
	if rangeErr != nil {
		return 0, fmt.Errorf("HEAD %s; GET %s", probeAttempt(status, err), probeAttempt(rangeStatus, rangeErr))
	}
	return rangeStatus, nil
}

// probeAttempt describes one probe attempt for the message a failed probe
// produces: the cause, without the method and URL the caller already names.
func probeAttempt(status int, err error) string {
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return urlErr.Err.Error()
		}
		return err.Error()
	}
	return fmt.Sprintf("status %d", status)
}

func (p *Phase) request(ctx context.Context, method, url string, header http.Header) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, err
	}
	if header != nil {
		req.Header = header
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if method == http.MethodGet {
		_, _ = io.CopyN(io.Discard, resp.Body, 1)
	}
	return resp.StatusCode, nil
}

// checkHosting proves the hosting vCenter answers, accepts our credentials, and
// holds the objects spec.deploymentTarget names, each reported by path. The
// target is the authority: the spec's failureDomain datacenters and clusters are
// the ones this operator creates *inside* the nested vCenter, which does not
// exist yet (design §14.5).
func (p *Phase) checkHosting(ctx context.Context, env *v1alpha1.NestedEnvironment) error {
	if p.kube == nil || p.cache == nil {
		return fmt.Errorf("preflight: no vCenter access configured")
	}
	ctx, cancel := context.WithTimeout(ctx, vsphereBudget)
	defer cancel()

	target, err := vsphere.ResolveFor(ctx, p.kube, env)
	if err != nil {
		return resolveFailure(err)
	}

	c, err := p.cache.Get(ctx, target.Config)
	if err != nil {
		return &failure{
			reason:  ReasonVCenterUnreachable,
			message: fmt.Sprintf("preflight: vCenter %s: %v", target.Config.URL, err),
		}
	}
	if err := authenticate(ctx, c); err != nil {
		p.cache.Invalidate(target.Config)
		return &failure{
			reason:  ReasonVCenterUnreachable,
			message: fmt.Sprintf("preflight: vCenter %s as %q: %v", target.Config.URL, target.Config.Username, err),
		}
	}

	f, err := c.FinderAt(ctx, target.Datacenter)
	if err != nil {
		return lookupFailure(ReasonDatacenterMissing, fmt.Sprintf("datacenter %q", target.Datacenter), err)
	}
	if _, err := f.ClusterComputeResource(ctx, target.Cluster); err != nil {
		return lookupFailure(ReasonClusterMissing,
			fmt.Sprintf("cluster %q in datacenter %q", target.Cluster, target.Datacenter), err)
	}
	if target.Datastore != "" {
		if _, err := f.Datastore(ctx, target.Datastore); err != nil {
			return lookupFailure(ReasonDatastoreMissing,
				fmt.Sprintf("datastore %q in datacenter %q", target.Datastore, target.Datacenter), err)
		}
	}
	for _, network := range target.Networks {
		if _, err := f.Network(ctx, network); err != nil {
			return lookupFailure(ReasonNetworkMissing,
				fmt.Sprintf("network %q in datacenter %q", network, target.Datacenter), err)
		}
	}
	return nil
}

// authenticate makes the one authenticated call the check needs. A socket that
// accepts a connection is not a session that works: UserSession still answers
// after the session behind it was dropped, while SessionIsActive is a real RPC,
// so a rotated credential fails here rather than in the middle of a clone
// (design §14.8).
func authenticate(ctx context.Context, c *vsphere.Client) error {
	active, err := c.SessionManager.SessionIsActive(ctx)
	switch {
	case err != nil:
		return err
	case !active:
		return errors.New("session is not active")
	}
	return nil
}

// resolveFailure classifies a credential failure. A Secret that is not there yet
// (anything that is not missing credentials, including apierrors.IsNotFound) can
// appear, so it stays a wait. A Secret missing the target's pair cannot be fixed
// by waiting: a retry would only report Timeout once timeoutSeconds expired,
// blaming the vCenter for a misspelled server or a missing key.
func resolveFailure(err error) error {
	if errors.Is(err, vsphere.ErrNoCredentials) {
		return &failure{reason: ReasonCredentialsMissing, message: fmt.Sprintf("preflight: %v", err)}
	}
	return &failure{reason: ReasonVCenterUnreachable, transient: true, message: fmt.Sprintf("preflight: %v", err)}
}

// lookupFailure names the object only when the finder says it is absent: a
// lookup that failed for any other reason is the vCenter, not the target.
func lookupFailure(reason, what string, err error) error {
	if !ensure.IsNotFound(err) {
		reason = ReasonVCenterUnreachable
	}
	return &failure{reason: reason, message: fmt.Sprintf("preflight: %s: %v", what, err)}
}

// Delete does nothing: this phase creates no object. It exists so the phase can
// live in the same ordered list as the others.
func (p *Phase) Delete(context.Context, *v1alpha1.NestedEnvironment, *controller.DeleteScope) error {
	return nil
}

var _ controller.Phase = (*Phase)(nil)
