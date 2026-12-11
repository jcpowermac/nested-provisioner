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

package preflight

import (
	"context"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmware/govmomi/simulator"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
	"github.com/jcpowermac/nested-provisioner/internal/controller"
	"github.com/jcpowermac/nested-provisioner/internal/platform"
	"github.com/jcpowermac/nested-provisioner/internal/vsphere"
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
	if got := New(nil, nil, nil).Name(); got != "preflight" {
		t.Errorf("Name() = %q, want preflight", got)
	}
}

func TestReconcileReportsWhichOVFIsMissing(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/vcsa.ova": 200})
	p := New(srv.Client(), nil, nil)
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatal("Reconcile accepted a missing ESXi OVF")
	}
	if res.Reason != ReasonOVFNotFound {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonOVFNotFound)
	}
	if !strings.Contains(res.Message, "media.esxi.ovfURL") {
		t.Errorf("message %q does not name the field", res.Message)
	}
	if !strings.Contains(res.Message, "404") {
		t.Errorf("message %q does not say what happened", res.Message)
	}
}

// A 5xx is the OVA host having a bad day, not a bad spec: retry rather than
// fail the job — but the retry names itself, because a silent Ready=False is
// the bug this phase exists to fix.
func TestReconcileRequeuesOnServerError(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/esxi.ova": 503, "/vcsa.ova": 200})
	p := New(srv.Client(), nil, nil)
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
	if res.Reason != ReasonOVFUnreachable {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonOVFUnreachable)
	}
	if !strings.Contains(res.Message, "503") {
		t.Errorf("message %q does not report the status code", res.Message)
	}
}

// The live bug, as a test: np-test-1 sat at Ready=False with "media is
// converging" for minutes, Provisioned=True, nothing in the log. An unreachable
// OVA host must name itself and its cause in status.
func TestUnreachableOVFNamesTheURLAndTheCause(t *testing.T) {
	p := New(&http.Client{Timeout: time.Second}, nil, nil)
	e := env("http://127.0.0.1:1/esxi.ova", "http://127.0.0.1:1/vcsa.ova")

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil {
		t.Fatalf("a dial failure must not be a phase error: %v", err)
	}
	if res.Done {
		t.Fatal("Done = true when nothing could be reached")
	}
	if res.Reason != ReasonOVFUnreachable {
		t.Errorf("Reason = %q, want %q: status would say only \"preflight is converging\"", res.Reason, ReasonOVFUnreachable)
	}
	if !strings.Contains(res.Message, "http://127.0.0.1:1/esxi.ova") {
		t.Errorf("message %q does not name the URL", res.Message)
	}
	if !strings.Contains(res.Message, "connection refused") {
		t.Errorf("message %q does not say what the host answered", res.Message)
	}
}

// The budget, not the wall clock: a host that accepts the connection and never
// answers must fail the check in the budget, not hold the pass open.
func TestProbeGivesUpOnASilentHost(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	p := New(nil, nil, nil)
	p.budget = 100 * time.Millisecond
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	start := time.Now()
	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil {
		t.Fatalf("a silent host must not be a phase error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the probe took %v: it waited instead of using its budget", elapsed)
	}
	if res.Done || res.Reason != ReasonOVFUnreachable {
		t.Fatalf("Result = %+v, want a named OVFUnreachable retry", res)
	}
	if !strings.Contains(strings.ToLower(res.Message), "timeout") &&
		!strings.Contains(strings.ToLower(res.Message), "deadline") {
		t.Errorf("message %q does not report the timeout", res.Message)
	}
}

// An OVA host that refuses HEAD (501) still has to be usable: a one-byte GET is
// the fallback, and the check must not read the 864 MB body.
func TestProbeFallsBackToOneByteGet(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("x", 1<<20)))
	}))
	t.Cleanup(srv.Close)

	_, vcenterURL := startVCSim(t)
	kube, cache := fakeHosting(t, creds(hostOf(t, vcenterURL)))
	p := New(srv.Client(), kube, cache)
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")
	targetOn(e, vcenterURL, "DC0", "DC0_C0", "LocalDS_0", nil)

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil || !res.Done {
		t.Fatalf("Reconcile = %+v, %v, want Done", res, err)
	}
	want := []string{http.MethodHead, http.MethodGet, http.MethodHead, http.MethodGet}
	if strings.Join(methods, ",") != strings.Join(want, ",") {
		t.Errorf("methods = %v, want %v", methods, want)
	}
}

// The live defect: the CI OVA host answers GETs with the whole appliance but
// drops HEAD on the floor, so a HEAD-only check called a working host
// unreachable after 15s. Any HEAD failure has to fall back to a ranged GET.
func TestProbeFallsBackToARangedGetWhenHeadTimesOut(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		if r.Method == http.MethodHead {
			<-r.Context().Done() // never answer, exactly like the real host
			return
		}
		_, _ = w.Write([]byte("x"))
	}))
	t.Cleanup(srv.Close)

	p := New(srv.Client(), nil, nil)
	p.budget = 200 * time.Millisecond

	status, err := p.probe(context.Background(), srv.URL+"/esxi.ova")
	if err != nil {
		t.Fatalf("a host that only answers GET was reported unreachable: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the ranged GET", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != http.MethodHead || methods[1] != http.MethodGet {
		t.Fatalf("methods = %v, want HEAD then GET", methods)
	}
	if ranges[1] != "bytes=0-0" {
		t.Errorf("GET Range = %q, want bytes=0-0 (the appliance must not be downloaded)", ranges[1])
	}
}

// A 404 is an answer, not a HEAD failure: the URL is wrong, and asking again with
// GET would only say the same thing slower.
func TestProbeDoesNotRetryA404WithGet(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	p := New(srv.Client(), nil, nil)

	status, err := p.probe(context.Background(), srv.URL+"/esxi.ova")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 1 || methods[0] != http.MethodHead {
		t.Fatalf("methods = %v, want HEAD only", methods)
	}
}

// When both attempts fail the message has to name the method that failed last,
// because "HEAD" alone sent the first reader looking at the wrong half of the
// network path.
func TestProbeNamesTheMethodThatFailedLast(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close() // the GET never gets an answer
		}
	}))
	t.Cleanup(srv.Close)

	p := New(srv.Client(), nil, nil)
	p.budget = 2 * time.Second

	_, err := p.probe(context.Background(), srv.URL+"/esxi.ova")
	if err == nil {
		t.Fatal("probe succeeded with a dead GET")
	}
	if !strings.Contains(err.Error(), "GET") {
		t.Errorf("error %q does not name the method that failed last", err)
	}
	if !strings.Contains(err.Error(), "405") {
		t.Errorf("error %q does not report what HEAD answered", err)
	}
}

func TestDeleteIsANoOp(t *testing.T) {
	p := New(nil, nil, nil)
	e := env("http://example/esxi.ova", "http://example/vcsa.ova")
	if err := p.Delete(context.Background(), e, &controller.DeleteScope{}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

// An implementation that only probed the ESXi OVF would pass every other test
// here, so this one names the vCenter OVF.
func TestReconcileReportsAMissingVCenterOVF(t *testing.T) {
	srv := ovfServer(t, map[string]int{"/esxi.ova": 200})
	p := New(srv.Client(), nil, nil)
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatal("Reconcile accepted a missing vCenter OVF")
	}
	if !strings.Contains(res.Message, "media.vcenter.ovfURL") {
		t.Errorf("message %q does not name the vCenter OVF", res.Message)
	}
}

// startVCSim gives the checks a real (simulated) vCenter: DC0, DC0_C0, and its
// datastore. Networks and the Lease are the test's choice.
func startVCSim(t *testing.T) (*simulator.Model, string) {
	t.Helper()
	m := simulator.VPX()
	m.Datacenter = 1
	m.Cluster = 1
	m.Host = 1
	m.Machine = 0
	if err := m.Create(); err != nil {
		t.Fatalf("vcsim model: %v", err)
	}
	srv := m.Service.NewServer()
	t.Cleanup(func() { srv.Close(); m.Remove() })
	return m, srv.URL.String()
}

// targetOn points the environment at one vCenter and its inventory. It is the only
// statement of placement, so no Lease object exists in any of these tests.
func targetOn(e *v1alpha1.NestedEnvironment, server, datacenter, cluster, datastore string, networks []string) {
	e.Spec.DeploymentTarget = v1alpha1.DeploymentTarget{
		Server:         server,
		Datacenter:     datacenter,
		ComputeCluster: cluster,
		Datastore:      datastore,
		Networks:       networks,
	}
}

// fakeHosting returns the client and cache the vCenter checks need, with the
// objects the test puts in the fake client.
func fakeHosting(t *testing.T, objs ...client.Object) (client.Client, *vsphere.Cache) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	cache := vsphere.NewCache(vsphere.CacheOptions{})
	t.Cleanup(func() { cache.Close(context.Background()) })
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(), cache
}

// hostingPhase wires a phase against vcsim with whatever objects the test puts
// in the fake client, and an OVA check that always passes.
func hostingPhase(t *testing.T, objs ...client.Object) (*Phase, *v1alpha1.NestedEnvironment) {
	t.Helper()
	kube, cache := fakeHosting(t, objs...)
	srv := ovfServer(t, map[string]int{"/esxi.ova": 200, "/vcsa.ova": 200})
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")
	return New(srv.Client(), kube, cache), e
}

// creds builds the cloud-provider-shaped secret: one pair per vCenter, keyed by
// the name the lease reports, which is what Resolve now requires.
func creds(server string) *corev1.Secret {
	key := vsphere.CredentialKey(server)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: "vsphere-infra-helpers"},
		Data: map[string][]byte{
			key + ".username": []byte("user"),
			key + ".password": []byte("pass"),
		},
	}
}

// The vCenter answers, authenticates, and holds everything spec.deploymentTarget
// names. No Lease exists: an environment without one preflights normally.
func TestReconcilePassesWhenTheDeploymentTargetExists(t *testing.T) {
	_, url := startVCSim(t)
	p, e := hostingPhase(t, creds(hostOf(t, url)))
	targetOn(e, url, "DC0", "DC0_C0", "LocalDS_0", []string{"DC0_DVPG0"})

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil || !res.Done {
		t.Fatalf("Reconcile = %+v, %v, want Done with the target's objects present", res, err)
	}
}

// A socket that answers is not a session that works: a rotated credential must
// fail here, named, instead of in the middle of a clone. The dead client is
// dropped so the next pass reconnects with the current Secret (design §14.8).
func TestReconcileReportsAFailedAuthentication(t *testing.T) {
	_, url := startVCSim(t)
	srv := ovfServer(t, map[string]int{"/esxi.ova": 200, "/vcsa.ova": 200})
	e := env(srv.URL+"/esxi.ova", srv.URL+"/vcsa.ova")
	targetOn(e, url, "DC0", "DC0_C0", "LocalDS_0", nil)
	kube, cache := fakeHosting(t, creds(hostOf(t, url)))

	// Prime the cache with exactly the connection the phase will resolve, then log
	// it out: the session behind the cached client is dead.
	target, err := vsphere.ResolveFor(context.Background(), kube, e)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	c, err := cache.Get(context.Background(), target.Config)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	c.Logout(context.Background())

	res, err := New(srv.Client(), kube, cache).Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("Reconcile accepted a client with no session: %+v", res)
	}
	if res.Reason != ReasonVCenterUnreachable {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonVCenterUnreachable)
	}
	if !strings.Contains(res.Message, `as "user"`) {
		t.Errorf("message %q does not report the authentication failure", res.Message)
	}
	if got := cache.Len(); got != 0 {
		t.Errorf("cache still holds %d client(s): the next pass would reuse the dead session", got)
	}
}

// The hosting vCenter not answering is the failure design §14.5 is about: it must
// be named, in seconds, not left at Ready=False.
func TestReconcileReportsAnUnreachableVCenter(t *testing.T) {
	p, e := hostingPhase(t, creds("127.0.0.1:1"))
	targetOn(e, "https://127.0.0.1:1/sdk", "DC0", "DC0_C0", "LocalDS_0", []string{"DC0_DVPG0"})

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("Reconcile accepted an unreachable vCenter: %+v", res)
	}
	if res.Reason != ReasonVCenterUnreachable {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonVCenterUnreachable)
	}
	if !strings.Contains(res.Message, "127.0.0.1:1") {
		t.Errorf("message %q does not name the server", res.Message)
	}
}

func TestReconcileReportsAMissingDatacenter(t *testing.T) {
	_, url := startVCSim(t)
	p, e := hostingPhase(t, creds(hostOf(t, url)))
	targetOn(e, url, "nested-does-not-exist", "DC0_C0", "LocalDS_0", nil)

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("Reconcile accepted a missing datacenter: %+v", res)
	}
	if res.Reason != ReasonDatacenterMissing {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonDatacenterMissing)
	}
	if !strings.Contains(res.Message, "nested-does-not-exist") {
		t.Errorf("message %q does not name the datacenter by path", res.Message)
	}
}

func TestReconcileReportsAMissingCluster(t *testing.T) {
	_, url := startVCSim(t)
	p, e := hostingPhase(t, creds(hostOf(t, url)))
	targetOn(e, url, "DC0", "nested-cluster-0", "LocalDS_0", nil)

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("Reconcile accepted a missing cluster: %+v", res)
	}
	if res.Reason != ReasonClusterMissing {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonClusterMissing)
	}
	if !strings.Contains(res.Message, "nested-cluster-0") {
		t.Errorf("message %q does not name the cluster", res.Message)
	}
}

func TestReconcileReportsAMissingDatastore(t *testing.T) {
	_, url := startVCSim(t)
	p, e := hostingPhase(t, creds(hostOf(t, url)))
	targetOn(e, url, "DC0", "DC0_C0", "nested-ds-0", nil)

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("Reconcile accepted a missing datastore: %+v", res)
	}
	if res.Reason != ReasonDatastoreMissing {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonDatastoreMissing)
	}
	if !strings.Contains(res.Message, "nested-ds-0") {
		t.Errorf("message %q does not name the datastore", res.Message)
	}
}

func TestReconcileReportsAMissingNetwork(t *testing.T) {
	_, url := startVCSim(t)
	p, e := hostingPhase(t, creds(hostOf(t, url)))
	targetOn(e, url, "DC0", "DC0_C0", "LocalDS_0", []string{"ci-vlan-981"})

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("Reconcile accepted a missing network: %+v", res)
	}
	if res.Reason != ReasonNetworkMissing {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonNetworkMissing)
	}
	if !strings.Contains(res.Message, "ci-vlan-981") {
		t.Errorf("message %q does not name the network", res.Message)
	}
}

// A Secret that is not there yet can appear, so it is a named, retried wait and
// not a phase error. There is no lease to wait for: nothing else gates the target.
func TestReconcileWaitsForAMissingSecret(t *testing.T) {
	_, url := startVCSim(t)
	p, e := hostingPhase(t)
	targetOn(e, url, "DC0", "DC0_C0", "LocalDS_0", nil)

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err != nil {
		t.Fatalf("a missing Secret must not be a phase error: %v", err)
	}
	if res.Done || res.RequeueAfter <= 0 {
		t.Fatalf("Result = %+v, want a requeue", res)
	}
	if res.Reason != ReasonVCenterUnreachable {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonVCenterUnreachable)
	}
	if !strings.Contains(res.Message, "nested-vcenter") {
		t.Errorf("message %q does not name the Secret", res.Message)
	}
}

// A Secret that exists but holds no pair for spec.deploymentTarget.server is
// terminal: a misspelled server or a missing key is not fixed by waiting, and
// retrying would sit Ready=False/VCenterUnreachable and then report Timeout.
func TestReconcileReportsAMissingCredentialPair(t *testing.T) {
	_, url := startVCSim(t)
	// The Secret carries a pair, just not the one the target's server selects.
	p, e := hostingPhase(t, creds("some-other-vcenter.example.com"))
	targetOn(e, url, "DC0", "DC0_C0", "LocalDS_0", nil)

	res, err := p.Reconcile(context.Background(), e, &platform.Topology{Environment: e.Name})
	if err == nil {
		t.Fatalf("a Secret without the target's pair must be a phase error (Degraded), got %+v", res)
	}
	if res.Reason != ReasonCredentialsMissing {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonCredentialsMissing)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v: a missing credential pair cannot clear on its own", res.RequeueAfter)
	}
	if !strings.Contains(res.Message, hostOf(t, url)+".username") {
		t.Errorf("message %q does not name the key the Secret is missing", res.Message)
	}
}

// The stuck-Ready bug end to end: through the reconciler, an unreachable OVA host
// must produce a status reason naming the check, never a bare "converging".
func TestReconcilerReportsTheCheckThatFailed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	e := env("http://127.0.0.1:1/esxi.ova", "http://127.0.0.1:1/vcsa.ova")
	targetOn(e, "https://127.0.0.1:1/sdk", "DC0", "DC0_C0", "LocalDS_0", []string{"DC0_DVPG0"})
	e.CreationTimestamp = metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	e.Spec.Hosts = []v1alpha1.Host{{Name: "ci-op-abc-1-1", FailureDomain: "zone-1"}}
	e.Spec.Sizing = v1alpha1.Sizing{CPUs: 8, MemoryMiB: 16384, DiskGiB: 1024}

	kube := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(e).WithStatusSubresource(&v1alpha1.NestedEnvironment{}).Build()
	r := &controller.Reconciler{
		Client: kube,
		Scheme: scheme,
		Phases: []controller.Phase{New(&http.Client{Timeout: time.Second}, nil, nil)},
		Clock:  func() time.Time { return time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC) },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: e.Namespace, Name: e.Name,
	}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got v1alpha1.NestedEnvironment
	if err := kube.Get(context.Background(), types.NamespacedName{Namespace: e.Namespace, Name: e.Name}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	var ready *metav1.Condition
	for i := range got.Status.Conditions {
		if got.Status.Conditions[i].Type == v1alpha1.ConditionReady {
			ready = &got.Status.Conditions[i]
		}
	}
	if ready == nil {
		t.Fatal("no Ready condition")
	}
	if ready.Reason != "preflight/"+ReasonOVFUnreachable {
		t.Errorf("Ready reason = %q, want preflight/%s", ready.Reason, ReasonOVFUnreachable)
	}
	if strings.Contains(ready.Message, "is converging") {
		t.Errorf("Ready message = %q: the status does not say what is wrong", ready.Message)
	}
	if !strings.Contains(ready.Message, "http://127.0.0.1:1/esxi.ova") {
		t.Errorf("Ready message = %q, does not name the URL", ready.Message)
	}
}

// hostOf is the credential key for a vcsim URL: the host:port the secret is keyed by.
func hostOf(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := neturl.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %q: %v", rawURL, err)
	}
	return u.Host
}
