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
