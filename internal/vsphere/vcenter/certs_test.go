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

package vcenter

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pemCertFor stands in for a certificate: the bundle is assembled by text, and
// nothing here parses the DER.
func pemCertFor(name string) string {
	return "-----BEGIN CERTIFICATE-----\n" + name + "\n-----END CERTIFICATE-----\n"
}

func pemCRLFor(name string) string {
	return "-----BEGIN X509 CRL-----\n" + name + "\n-----END X509 CRL-----\n"
}

// zipOf builds a zip whose entries are in the given order, so a test can show
// that insertion order does not reach the bundle.
func zipOf(t *testing.T, names ...string) []byte {
	t.Helper()
	contents := map[string]string{}
	for _, name := range names {
		contents[name] = pemCertFor(name)
	}
	return zipWith(t, names, contents)
}

func zipWith(t *testing.T, names []string, contents map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %q: %v", name, err)
		}
		if _, err := w.Write([]byte(contents[name])); err != nil {
			t.Fatalf("zip write %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// bundleServer serves body at the appliance's path over TLS, because the real
// one is HTTPS with a certificate nobody trusts yet.
func bundleServer(t *testing.T, body []byte, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != bundlePath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fetch(t *testing.T, srv *httptest.Server) (string, error) {
	t.Helper()
	return FetchCABundle(context.Background(), srv.URL, srv.Client())
}

// The Ansible published certs/lin/*.0 as additional_ca_cert.pem; the same
// entries, and nothing from the other platforms, are the bundle.
func TestFetchCABundleReturnsEveryLinuxCA(t *testing.T) {
	body := zipOf(t,
		"certs/lin/aaaa1111.0",
		"certs/lin/bbbb2222.0",
		"certs/lin/bbbb2222.1",
		"certs/win/aaaa1111.0",
		"certs/mac/aaaa1111.0",
		"certs/lin/nested/cccc3333.0",
	)
	srv := bundleServer(t, body, http.StatusOK)

	bundle, err := fetch(t, srv)
	if err != nil {
		t.Fatalf("FetchCABundle: %v", err)
	}
	want := strings.Join([]string{
		strings.TrimSpace(pemCertFor("certs/lin/aaaa1111.0")),
		strings.TrimSpace(pemCertFor("certs/lin/bbbb2222.0")) + "\n" + strings.TrimSpace(pemCertFor("certs/lin/bbbb2222.1")),
	}, "\n")
	if bundle != want {
		t.Fatalf("bundle =\n%s\nwant\n%s", bundle, want)
	}
	if strings.Contains(bundle, "certs/win") || strings.Contains(bundle, "certs/mac") {
		t.Error("bundle carries a non-Linux certificate")
	}
	if strings.Contains(bundle, "nested/cccc3333.0") {
		t.Error("bundle carries an entry from a subdirectory")
	}
}

// A trailing slash on the address must not produce a doubled path.
func TestFetchCABundleAcceptsATrailingSlash(t *testing.T) {
	srv := bundleServer(t, zipOf(t, "certs/lin/aaaa1111.0"), http.StatusOK)

	bundle, err := FetchCABundle(context.Background(), srv.URL+"/", srv.Client())
	if err != nil {
		t.Fatalf("FetchCABundle: %v", err)
	}
	if !strings.Contains(bundle, strings.TrimSpace(pemCertFor("certs/lin/aaaa1111.0"))) {
		t.Fatalf("bundle = %q", bundle)
	}
}

// status.vcenter.caCert must not churn every reconcile: the bundle is sorted by
// entry name, which a zip's own entry order does not guarantee.
func TestFetchCABundleOrderIsStable(t *testing.T) {
	forward := bundleServer(t, zipOf(t, "certs/lin/aaaa.0", "certs/lin/bbbb.0", "certs/lin/cccc.0"), http.StatusOK)
	reverse := bundleServer(t, zipOf(t, "certs/lin/cccc.0", "certs/lin/bbbb.0", "certs/lin/aaaa.0"), http.StatusOK)

	first, err := fetch(t, forward)
	if err != nil {
		t.Fatalf("FetchCABundle: %v", err)
	}
	second, err := fetch(t, reverse)
	if err != nil {
		t.Fatalf("FetchCABundle: %v", err)
	}
	if first != second {
		t.Fatalf("bundle depends on zip entry order:\n%s\n---\n%s", first, second)
	}
	if strings.Index(first, "aaaa") > strings.Index(first, "bbbb") {
		t.Error("entries are not sorted by name")
	}
}

// A .1 beside a certificate is that certificate's CRL, not another CA.
func TestFetchCABundleSkipsTheCRLBesideACertificate(t *testing.T) {
	names := []string{"certs/lin/aaaa.0", "certs/lin/aaaa.1"}
	body := zipWith(t, names, map[string]string{
		"certs/lin/aaaa.0": pemCertFor("aaaa.0"),
		"certs/lin/aaaa.1": pemCRLFor("aaaa.1"),
	})
	srv := bundleServer(t, body, http.StatusOK)

	bundle, err := fetch(t, srv)
	if err != nil {
		t.Fatalf("FetchCABundle: %v", err)
	}
	if strings.Contains(bundle, "CRL") {
		t.Fatalf("bundle carries a CRL: %q", bundle)
	}
	if !strings.Contains(bundle, "aaaa.0") {
		t.Fatalf("bundle = %q, want the certificate", bundle)
	}
}

func TestFetchCABundleRejectsANonOKStatus(t *testing.T) {
	srv := bundleServer(t, nil, http.StatusInternalServerError)

	_, err := fetch(t, srv)
	if err == nil {
		t.Fatal("FetchCABundle succeeded on a 500")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Errorf("error = %v, want the status code", err)
	}
}

func TestFetchCABundleRejectsABodyThatIsNotAZip(t *testing.T) {
	srv := bundleServer(t, []byte("<html>login</html>"), http.StatusOK)

	_, err := fetch(t, srv)
	if err == nil {
		t.Fatal("FetchCABundle accepted a non-zip body")
	}
	if !strings.Contains(err.Error(), "not a zip") {
		t.Errorf("error = %v, want it to name the zip", err)
	}
}

func TestFetchCABundleRejectsAZipWithoutLinuxCAs(t *testing.T) {
	srv := bundleServer(t, zipOf(t, "certs/win/aaaa1111.0"), http.StatusOK)

	_, err := fetch(t, srv)
	if err == nil {
		t.Fatal("FetchCABundle accepted a zip with no certs/lin")
	}
	if !strings.Contains(err.Error(), caDir) {
		t.Errorf("error = %v, want it to name %s", err, caDir)
	}
}

func TestFetchCABundleRejectsAnEntryThatIsNotPEM(t *testing.T) {
	names := []string{"certs/lin/aaaa.0"}
	srv := bundleServer(t, zipWith(t, names, map[string]string{"certs/lin/aaaa.0": "garbage\n"}), http.StatusOK)

	_, err := fetch(t, srv)
	if err == nil {
		t.Fatal("FetchCABundle accepted a certs/lin entry that is not PEM")
	}
	if !strings.Contains(err.Error(), `entry "certs/lin/aaaa.0"`) {
		t.Errorf("error = %v, want it to name the entry", err)
	}
}

// The one thing that must never happen is an empty bundle reported as success:
// the phase would publish it as the trust anchor.
func TestFetchCABundleRejectsABundleWithNoCertificate(t *testing.T) {
	names := []string{"certs/lin/aaaa.1"}
	srv := bundleServer(t, zipWith(t, names, map[string]string{"certs/lin/aaaa.1": pemCRLFor("aaaa.1")}), http.StatusOK)

	bundle, err := fetch(t, srv)
	if err == nil {
		t.Fatalf("FetchCABundle returned %q with no certificate", bundle)
	}
	if !strings.Contains(err.Error(), "no certificate") {
		t.Errorf("error = %v, want it to say no certificate", err)
	}
}
