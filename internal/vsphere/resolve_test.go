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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A password key with no matching username names no vCenter the caller can
// connect to: ServersIn reports it instead of dropping it, so the gap is logged
// rather than silent.
func TestServersInReportsAPasswordWithoutAUsername(t *testing.T) {
	secret := &corev1.Secret{Data: map[string][]byte{
		"vc-a.username": []byte("user"),
		"vc-a.password": []byte("pass"),
		"vc-b.password": []byte("pass"),
	}}

	servers, orphaned := ServersIn(secret)
	if len(servers) != 1 || servers[0] != "vc-a" {
		t.Errorf("servers = %v, want [vc-a]", servers)
	}
	if len(orphaned) != 1 || orphaned[0] != "vc-b.password" {
		t.Errorf("orphaned = %v, want [vc-b.password]", orphaned)
	}
}

// Teardown and the sweep both build their connection from this function, so the
// key is spelled the way the Secret stores it: bare host:port, no scheme, no
// userinfo.
func TestCredentialForSpellsTheKeyAsTheSecretDoes(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-vcenter"},
		Data: map[string][]byte{
			"vc:443.username": []byte("user"),
			"vc:443.password": []byte("pass"),
		},
	}

	cfg, err := CredentialFor(secret, "https://vc:443/sdk")
	if err != nil {
		t.Fatalf("CredentialFor: %v", err)
	}
	if cfg.URL != "vc:443" || cfg.Username != "user" || cfg.Password != "pass" {
		t.Errorf("cfg = %+v, want the pair keyed by vc:443", cfg)
	}

	if _, err := CredentialFor(secret, "https://other:443/sdk"); err == nil {
		t.Error("CredentialFor accepted a server the Secret has no pair for")
	}
}
