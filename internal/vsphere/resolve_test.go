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

package vsphere

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jcpowermac/nested-provisioner/api/v1alpha1"
)

// The credential key is the contract between this operator and whoever writes the
// Secret, so the expected keys are spelled out literally: deriving them by calling
// CredentialKey would let a normalisation change pass the tests and fail live.
func TestCredentialKey(t *testing.T) {
	tests := map[string]string{
		"vc":                                "vc",
		"vc.example.com":                    "vc.example.com",
		"127.0.0.1:443":                     "127.0.0.1:443",
		"[::1]:443":                         "[::1]:443",
		"vc.example.com.":                   "vc.example.com.",
		"https://vc.example.com":            "vc.example.com",
		"https://vc.example.com/sdk":        "vc.example.com",
		"http://vc.example.com/sdk/":        "vc.example.com",
		"https://user:pass@vc.example.com/": "vc.example.com",
		"  vc.example.com  ":                "vc.example.com",
	}
	for server, want := range tests {
		if got := CredentialKey(server); got != want {
			t.Errorf("CredentialKey(%q) = %q, want %q", server, got, want)
		}
	}
}

func resolveClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func secretFor(t *testing.T, server string) *corev1.Secret {
	t.Helper()
	key := CredentialKey(server)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: "vsphere-infra-helpers"},
		Data: map[string][]byte{
			key + ".username": []byte("user"),
			key + ".password": []byte("pass"),
		},
	}
}

// envFor builds an environment whose placement is entirely in the spec. The
// lease is whatever the caller passes, which is nothing for a plain environment.
func envFor(lease v1alpha1.LeaseReference) *v1alpha1.NestedEnvironment {
	return &v1alpha1.NestedEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "env-1", Namespace: "vsphere-infra-helpers"},
		Spec: v1alpha1.NestedEnvironmentSpec{
			Lease:             lease,
			CredentialsSecret: corev1.LocalObjectReference{Name: "nested-vcenter"},
			DeploymentTarget: v1alpha1.DeploymentTarget{
				Server:         "https://vcenter-130.ci.example.com/sdk",
				Datacenter:     "/DC0",
				ComputeCluster: "/DC0/host/DC0_C0",
				Datastore:      "/DC0/datastore/LocalDS_0",
				Networks:       []string{"DC0_DVPG0"},
			},
		},
	}
}

// An environment with no lease is normal: preflight and every phase reach the
// vCenter the spec names, with no Lease object in the cluster at all.
func TestResolveForNeedsNoLease(t *testing.T) {
	target, err := ResolveFor(context.Background(),
		resolveClient(t, secretFor(t, "vcenter-130.ci.example.com")), envFor(v1alpha1.LeaseReference{}))
	if err != nil {
		t.Fatalf("ResolveFor() error = %v", err)
	}
	want := Target{
		Config:     Config{URL: "https://vcenter-130.ci.example.com/sdk", Username: "user", Password: "pass", Insecure: true},
		Datacenter: "DC0",
		Cluster:    "DC0_C0",
		Networks:   []string{"DC0_DVPG0"},
		Datastore:  "LocalDS_0",
	}
	if !reflect.DeepEqual(target, want) {
		t.Errorf("ResolveFor() = %+v, want %+v", target, want)
	}
}

// A lease in the spec changes nothing: it is provenance, so the target is byte
// identical to the one an environment without a lease gets.
func TestResolveForIgnoresTheLease(t *testing.T) {
	c := resolveClient(t, secretFor(t, "vcenter-130.ci.example.com"))

	without, err := ResolveFor(context.Background(), c, envFor(v1alpha1.LeaseReference{}))
	if err != nil {
		t.Fatalf("ResolveFor() without a lease: %v", err)
	}
	with, err := ResolveFor(context.Background(), c, envFor(v1alpha1.LeaseReference{Name: "lease-1", Namespace: "vsphere-infra-helpers"}))
	if err != nil {
		t.Fatalf("ResolveFor() with a lease: %v", err)
	}
	if !reflect.DeepEqual(with, without) {
		t.Errorf("a lease changed the target: with %+v, without %+v", with, without)
	}
}

// govmomi prefers credentials embedded in the URL over Config.Username/Password,
// so a server spelled with userinfo must not reach the connection: the Secret is
// the only credential source.
func TestResolveForStripsUserinfoFromTheURL(t *testing.T) {
	for _, server := range []string{
		"administrator:other@vcenter-130.ci.example.com",
		"https://administrator:other@vcenter-130.ci.example.com/sdk",
	} {
		env := envFor(v1alpha1.LeaseReference{})
		env.Spec.DeploymentTarget.Server = server

		target, err := ResolveFor(context.Background(), resolveClient(t, secretFor(t, "vcenter-130.ci.example.com")), env)
		if err != nil {
			t.Fatalf("ResolveFor(%q) error = %v", server, err)
		}
		if strings.Contains(target.Config.URL, "@") {
			t.Errorf("Config.URL %q still carries userinfo", target.Config.URL)
		}
		if target.Config.Username != "user" || target.Config.Password != "pass" {
			t.Errorf("credentials = %q/%q, want the Secret's", target.Config.Username, target.Config.Password)
		}
	}
}

// The server selects the credential pair, so a Secret without it is a named
// failure rather than a connection with empty credentials. The sentinel is what
// lets preflight call it terminal: waiting cannot add a key to a Secret.
func TestResolveForReportsMissingCredentials(t *testing.T) {
	empty := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter", Namespace: "vsphere-infra-helpers"}}

	_, err := ResolveFor(context.Background(), resolveClient(t, empty), envFor(v1alpha1.LeaseReference{}))
	if err == nil {
		t.Fatal("ResolveFor() succeeded with no credentials")
	}
	if !errors.Is(err, ErrNoCredentials) {
		t.Errorf("error %v does not wrap ErrNoCredentials", err)
	}
	for _, want := range []string{"vcenter-130.ci.example.com.username", "vcenter-130.ci.example.com.password"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}
