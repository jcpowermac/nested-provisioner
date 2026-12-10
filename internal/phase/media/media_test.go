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

package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
)

func env(esxiURL, vcenterURL string) *v1alpha1.NestedEnvironment {
	return &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "ci-op-abc-1", Namespace: "vsphere-infra-helpers"},
		Spec: v1alpha1.NestedEnvironmentSpec{
			Lease:             v1alpha1.LeaseReference{Name: "lease-1"},
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			Media: v1alpha1.MediaSpec{
				ESXi:    v1alpha1.OVFSource{OVFURL: esxiURL, Version: "7.0u3q"},
				VCenter: v1alpha1.OVFSource{OVFURL: vcenterURL, Version: "8.0u2c"},
			},
			FailureDomains: []v1alpha1.FailureDomain{{
				Name: "zone-1", Datacenter: "cidatacenter-nested-0",
				Cluster: "cicluster-nested-0", Networks: []string{"VM Network"},
			}},
		},
	}
}

// ovfServer serves OVFs at the paths the test asks for, with the status the test
// chooses per path.
func ovfServer(t *testing.T, status map[string]int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead && r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		code, ok := status[r.URL.Path]
		if !ok {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPhaseName(t *testing.T) {
	if got := New(nil).Name(); got != "media" {
		t.Errorf("Name() = %q, want media", got)
	}
}

func TestReconcileDoneWhenBothOVFsResolve(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/esxi.ova": 200, "/vcsa.ova": 200})
	p := New(srv.Client())
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Done {
		t.Fatalf("Done = false, want true: %+v", res)
	}
}

func TestReconcileReportsWhichOVFIsMissing(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/vcsa.ova": 200})
	p := New(srv.Client())
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	_, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatal("Reconcile accepted a missing ESXi OVF")
	}
	if !strings.Contains(err.Error(), "media.esxi.ovfURL") {
		t.Errorf("error %q does not name the field", err)
	}
	if !strings.Contains(err.Error(), "404") {
		t.Errorf("error %q does not say what happened", err)
	}
}

// A 5xx is the OVA host having a bad day, not a bad spec: retry rather than
// fail the job.
func TestReconcileRequeuesOnServerError(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/esxi.ova": 503, "/vcsa.ova": 200})
	p := New(srv.Client())
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil {
		t.Fatalf("a 5xx must not be a phase error: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true on a 5xx")
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue requested for a transient failure")
	}
	if res.RequeueAfter > time.Minute {
		t.Errorf("RequeueAfter = %v, want something short", res.RequeueAfter)
	}
}

func TestReconcileRequeuesOnNetworkError(t *testing.T) {
	// A client pointed at a closed port: the request fails without a response.
	p := New(&http.Client{Timeout: time.Second})
	e := env("http://127.0.0.1:1/esxi.ova", "http://127.0.0.1:1/vcsa.ova")

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil {
		t.Fatalf("a dial failure must not be a phase error: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true when nothing could be reached")
	}
	if res.RequeueAfter <= 0 {
		t.Error("no requeue requested for an unreachable OVA host")
	}
}

func TestDeleteIsANoOp(t *testing.T) {
	p := New(nil)
	e := env("http://example/esxi.ova", "http://example/vcsa.ova")
	if err := p.Delete(context.Background(), e, &controller.DeleteScope{}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

// An implementation that only probed the ESXi OVF would pass every other test
// here, so this one names the vCenter OVF.
func TestReconcileReportsAMissingVCenterOVF(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/esxi.ova": 200})
	p := New(srv.Client())
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	_, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatal("Reconcile accepted a missing vCenter OVF")
	}
	if !strings.Contains(err.Error(), "media.vcenter.ovfURL") {
		t.Errorf("error %q does not name the vCenter OVF", err)
	}
}
