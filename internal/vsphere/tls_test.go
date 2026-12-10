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
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The nested vCenter is self-signed, and the step copies this PEM into
// additional_ca_cert.pem, so it must be the leaf the guest presents.
func TestCACertReturnsTheLeaf(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	t.Cleanup(srv.Close)

	addr := strings.TrimPrefix(srv.URL, "https://")
	pemValue, err := CACert(context.Background(), addr, 5*time.Second)
	if err != nil {
		t.Fatalf("CACert: %v", err)
	}
	if !strings.HasPrefix(pemValue, "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("CACert returned %q, want PEM", pemValue[:min(len(pemValue), 40)])
	}
	// It must be the server's own certificate, not a chain we invented.
	want, err := encodeCert(srv.Certificate())
	if err != nil {
		t.Fatalf("encode server certificate: %v", err)
	}
	if pemValue != want {
		t.Error("CACert did not return the certificate the server presents")
	}
}

func TestCACertReportsAnUnreachableEndpoint(t *testing.T) {
	if _, err := CACert(context.Background(), "127.0.0.1:1", 500*time.Millisecond); err == nil {
		t.Fatal("CACert succeeded against a closed port")
	}
}

func TestCACertRespectsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CACert(ctx, "127.0.0.1:1", time.Second); err == nil {
		t.Fatal("CACert ignored a cancelled context")
	}
}
