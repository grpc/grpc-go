/*
 *
 * Copyright 2026 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package pemfile

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"os"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc/credentials/tls/certprovider"
	"google.golang.org/grpc/testdata"
)

// TestCanonical_DistinctOptions verifies that options which differ in any field
// never share a canonical form. The canonical form is the key under which
// provider instances are shared, so two options with the same canonical form
// are served by the same provider.
func (s) TestCanonical_DistinctOptions(t *testing.T) {
	tests := []struct {
		name string
		a, b Options
	}{
		{
			name: "colon moves from cert file to key file",
			a:    Options{CertFile: "cert:key", KeyFile: "private"},
			b:    Options{CertFile: "cert", KeyFile: "key:private"},
		},
		{
			name: "colon moves from key file to root file",
			a:    Options{CertFile: "cert", KeyFile: "key:x", RootFile: "ca"},
			b:    Options{CertFile: "cert", KeyFile: "key", RootFile: "x:ca"},
		},
		{
			name: "colon moves from root file to SPIFFE bundle map file",
			a:    Options{RootFile: "/x:/y", SPIFFEBundleMapFile: "/z"},
			b:    Options{RootFile: "/x", SPIFFEBundleMapFile: "/y:/z"},
		},
		{
			name: "trailing colon instead of an empty field",
			a:    Options{RootFile: "a:b"},
			b:    Options{RootFile: "a", SPIFFEBundleMapFile: "b:"},
		},
		{
			name: "file name that looks like a refresh duration",
			a:    Options{RootFile: "a:1h0m0s", RefreshDuration: time.Hour},
			b:    Options{RootFile: "a", SPIFFEBundleMapFile: "1h0m0s", RefreshDuration: time.Hour},
		},
		{
			name: "file name that contains quotes and a colon",
			a:    Options{RootFile: `a":"b`},
			b:    Options{RootFile: "a", SPIFFEBundleMapFile: "b"},
		},
		{
			name: "refresh duration only",
			a:    Options{RootFile: "a:b", RefreshDuration: time.Minute},
			b:    Options{RootFile: "a:b", RefreshDuration: time.Hour},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if a, b := test.a.canonical(), test.b.canonical(); bytes.Equal(a, b) {
				t.Errorf("Options %+v and %+v have the same canonical form %q", test.a, test.b, a)
			}
		})
	}
}

// TestProvider_FileNamesWithColons verifies that two file_watcher
// configurations which name different files are not served by the same
// provider, for identity certificates and for root certificates. The
// configurations go through ParseConfig() and Build(), like the ones from an
// xDS bootstrap file.
func (s) TestProvider_FileNamesWithColons(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("File names cannot contain a colon on Windows")
	}

	tests := []struct {
		name string
		// files maps the names of the files watched by the two providers to
		// the testdata files they are copied from.
		files   map[string]string
		configs [2]map[string]string
		opts    certprovider.BuildOptions
	}{
		{
			name: "identity",
			files: map[string]string{
				"cert:key":    "x509/client1_cert.pem",
				"private":     "x509/client1_key.pem",
				"cert":        "x509/client2_cert.pem",
				"key:private": "x509/client2_key.pem",
			},
			configs: [2]map[string]string{
				{"certificate_file": "cert:key", "private_key_file": "private"},
				{"certificate_file": "cert", "private_key_file": "key:private"},
			},
			opts: certprovider.BuildOptions{WantIdentity: true},
		},
		{
			name: "root",
			files: map[string]string{
				"cert":  "x509/client1_cert.pem",
				"key:x": "x509/client1_key.pem",
				"key":   "x509/client1_key.pem",
				"ca":    "x509/client_ca_cert.pem",
				"x:ca":  "x509/server_ca_cert.pem",
			},
			configs: [2]map[string]string{
				{"certificate_file": "cert", "private_key_file": "key:x", "ca_certificate_file": "ca"},
				{"certificate_file": "cert", "private_key_file": "key", "ca_certificate_file": "x:ca"},
			},
			opts: certprovider.BuildOptions{WantRoot: true},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for name, src := range test.files {
				data, err := os.ReadFile(testdata.Path(src))
				if err != nil {
					t.Fatalf("os.ReadFile(%q) failed: %v", src, err)
				}
				if err := os.WriteFile(name, data, 0600); err != nil {
					t.Fatalf("os.WriteFile(%q) failed: %v", name, err)
				}
			}

			// Both providers are alive at the same time, in both build orders.
			for _, order := range [][2]int{{0, 1}, {1, 0}} {
				func() {
					var providers []certprovider.Provider
					for _, idx := range order {
						cfg, err := json.Marshal(test.configs[idx])
						if err != nil {
							t.Fatalf("json.Marshal(%v) failed: %v", test.configs[idx], err)
						}
						provider, err := certprovider.GetProvider(PluginName, json.RawMessage(cfg), test.opts)
						if err != nil {
							t.Fatalf("certprovider.GetProvider(%s) failed: %v", cfg, err)
						}
						defer provider.Close()
						providers = append(providers, provider)
					}
					for i, idx := range order {
						ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
						km, err := providers[i].KeyMaterial(ctx)
						cancel()
						if err != nil {
							t.Fatalf("provider.KeyMaterial() failed: %v", err)
						}
						verifyKeyMaterialFromFiles(t, km, test.configs[idx], test.opts)
					}
				}()
			}
		})
	}
}

// verifyKeyMaterialFromFiles checks that the key material comes from the files
// named in the given file_watcher configuration.
func verifyKeyMaterialFromFiles(t *testing.T, km *certprovider.KeyMaterial, config map[string]string, opts certprovider.BuildOptions) {
	t.Helper()

	if opts.WantIdentity {
		want, err := tls.LoadX509KeyPair(config["certificate_file"], config["private_key_file"])
		if err != nil {
			t.Fatalf("tls.LoadX509KeyPair() failed: %v", err)
		}
		if len(km.Certs) != 1 || !bytes.Equal(km.Certs[0].Certificate[0], want.Certificate[0]) {
			t.Errorf("Provider configured with %v returned a different identity certificate", config)
		}
	}
	if opts.WantRoot {
		data, err := os.ReadFile(config["ca_certificate_file"])
		if err != nil {
			t.Fatalf("os.ReadFile() failed: %v", err)
		}
		want := x509.NewCertPool()
		if !want.AppendCertsFromPEM(data) {
			t.Fatalf("Failed to parse root certificates in %q", config["ca_certificate_file"])
		}
		if km.Roots == nil || !km.Roots.Equal(want) {
			t.Errorf("Provider configured with %v returned different root certificates", config)
		}
	}
}
