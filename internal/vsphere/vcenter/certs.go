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

// Package vcenter reads the trusted CA bundle a nested vCenter appliance serves.
package vcenter

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const (
	// bundlePath is where the VCSA serves its trusted CAs, unauthenticated
	// (getcerts.yml:8).
	bundlePath = "/certs/download.zip"
	// caDir is the bundle's Linux directory: one file per trusted CA.
	caDir = "certs/lin/"
	// pemCert is what makes an entry a certificate rather than a CRL.
	pemCert = "-----BEGIN CERTIFICATE-----"
)

// FetchCABundle downloads the appliance's certs/download.zip and returns the
// certificates under certs/lin/ as one PEM bundle, sorted by entry name so the
// value is stable across reconciles.
//
// The appliance's own certificate is self-signed and not yet trusted, so client
// is expected to skip verification: this bundle is the trust anchor, not a
// trust decision (it is what the Ansible published as additional_ca_cert.pem).
func FetchCABundle(ctx context.Context, baseURL string, client *http.Client) (string, error) {
	url := strings.TrimSuffix(baseURL, "/") + bundlePath

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("vcenter: request %q: %w", url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("vcenter: download %q: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vcenter: download %q: status %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("vcenter: read %q: %w", url, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return "", fmt.Errorf("vcenter: %q is not a zip: %w", url, err)
	}

	var entries []*zip.File
	for _, f := range zr.File {
		// Only the Linux directory's direct children: certs/lin/<hash>.0 and .1.
		if name, ok := strings.CutPrefix(f.Name, caDir); ok && name != "" && !strings.Contains(name, "/") {
			entries = append(entries, f)
		}
	}
	if len(entries) == 0 {
		return "", fmt.Errorf("vcenter: %q has no %s entries", url, caDir)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	bundle := make([]string, 0, len(entries))
	for _, f := range entries {
		content, err := readEntry(f)
		if err != nil {
			return "", fmt.Errorf("vcenter: %q: %w", url, err)
		}
		if !strings.Contains(content, pemCert) {
			// OpenSSL's c_rehash puts the CRL beside the certificate as
			// <hash>.1; a CA bundle for the installer holds certificates.
			if strings.Contains(content, "-----BEGIN ") {
				continue
			}
			return "", fmt.Errorf("vcenter: %q: entry %q holds no PEM block", url, f.Name)
		}
		bundle = append(bundle, strings.TrimSpace(content))
	}
	if len(bundle) == 0 {
		return "", fmt.Errorf("vcenter: %q: no certificate in %s", url, caDir)
	}
	return strings.Join(bundle, "\n"), nil
}

func readEntry(f *zip.File) (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", fmt.Errorf("open entry %q: %w", f.Name, err)
	}
	defer rc.Close()

	content, err := io.ReadAll(rc)
	if err != nil {
		return "", fmt.Errorf("read entry %q: %w", f.Name, err)
	}
	return string(content), nil
}
