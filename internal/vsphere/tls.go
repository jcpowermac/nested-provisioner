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
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"strings"
	"time"
)

// CACertTimeout bounds fetching an appliance's certificate.
const CACertTimeout = 30 * time.Second

// CACert fetches the leaf certificate a TLS endpoint presents and returns it as
// PEM. The nested vCenter is self-signed, and the CI step copies this into
// additional_ca_cert.pem, so it has to be the certificate the guest will keep
// presenting — not a trust decision.
func CACert(ctx context.Context, address string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = CACertTimeout
	}
	host := address
	if !strings.Contains(host, ":") {
		host = net.JoinHostPort(host, "443")
	}

	dialer := &net.Dialer{Timeout: timeout}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := (&tls.Dialer{
		NetDialer: dialer,
		Config:    &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // we want the cert, not to trust it
	}).DialContext(dialCtx, "tcp", host)
	if err != nil {
		return "", fmt.Errorf("vsphere: fetch certificate from %q: %w", host, err)
	}
	defer conn.Close()

	state := conn.(*tls.Conn).ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return "", fmt.Errorf("vsphere: %q presented no certificate", host)
	}
	return encodeCert(state.PeerCertificates[0])
}

func encodeCert(cert *x509.Certificate) (string, error) {
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	if block == nil {
		return "", fmt.Errorf("vsphere: could not encode certificate")
	}
	return string(block), nil
}
