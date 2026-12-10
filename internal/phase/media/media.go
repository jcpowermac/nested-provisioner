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

// Package media verifies that the OVFs a NestedEnvironment names are actually
// reachable before any VM work starts. A missing OVF is a two-second failure
// here instead of a twenty-minute failure inside the clone.
package media

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

// retryInterval is how soon an unreachable OVA host is retried.
const retryInterval = 30 * time.Second

// timeout bounds a single probe. The OVA host is on the CI network, so a HEAD
// that takes longer than this is not going to succeed.
const timeout = 30 * time.Second

// Phase checks OVF reachability. It creates nothing, so Delete is a no-op.
type Phase struct {
	client *http.Client
}

// New returns the media phase. A nil client gets a default with a bound.
func New(client *http.Client) *Phase {
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	return &Phase{client: client}
}

// Name is the condition reason CI sees.
func (p *Phase) Name() string { return "media" }

// Reconcile probes both OVF URLs.
//
// A 4xx is permanent and reported as an error, because waiting cannot fix a
// misnamed OVF. A 5xx or a transport failure is transient and asks for a
// requeue, because the OVA host being briefly unavailable must not fail a job.
func (p *Phase) Reconcile(ctx context.Context, env *v1alpha1.NestedEnvironment, _ *platform.Topology) (controller.Result, error) {
	sources := []struct {
		field string
		url   string
	}{
		{"media.esxi.ovfURL", env.Spec.Media.ESXi.OVFURL},
		{"media.vcenter.ovfURL", env.Spec.Media.VCenter.OVFURL},
	}

	for _, src := range sources {
		status, transient, err := p.probe(ctx, src.url)
		switch {
		case err != nil || transient:
			return controller.Result{RequeueAfter: retryInterval}, nil
		case status >= 400 && status < 500:
			return controller.Result{}, fmt.Errorf("media: %s %s returned %d", src.field, src.url, status)
		case status >= 500:
			return controller.Result{RequeueAfter: retryInterval}, nil
		}
	}
	return controller.Result{Done: true}, nil
}

// probe performs a HEAD and reports the status, or transient=true when the OVA
// host could not be reached at all.
func (p *Phase) probe(ctx context.Context, url string) (status int, transient bool, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, url, nil)
	if err != nil {
		return 0, false, fmt.Errorf("media: %q: %w", url, err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, true, nil
	}
	defer resp.Body.Close()
	return resp.StatusCode, false, nil
}

// Delete does nothing: this phase creates no object. It exists so the phase can
// live in the same ordered list as the others.
func (p *Phase) Delete(context.Context, *v1alpha1.NestedEnvironment, *controller.DeleteScope) error {
	return nil
}

var _ controller.Phase = (*Phase)(nil)
