// Copyright 2026 colonel-byte
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package converge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	manifestType = "application/vnd.oci.image.manifest.v1+json"
	indexType    = "application/vnd.oci.image.index.v1+json"
)

func sha(b string) string {
	sum := sha256.Sum256([]byte(b))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// testRegistry serves just enough of the distribution API to resolve a reference: a package
// tagged v1, and one tagged other-arch that is published for s390x alone. It wants basic auth,
// and it serves a certificate nothing trusts, so a resolution that works has used both the pull
// secret and the CA bundle.
func testRegistry(t *testing.T) (host string, caBundle, dockerConfig []byte, requests *atomic.Int32) {
	t.Helper()

	manifest := `{"schemaVersion":2,"mediaType":"` + manifestType + `","config":{},"layers":[]}`
	index := `{"schemaVersion":2,"mediaType":"` + indexType + `","manifests":[{"mediaType":"` + manifestType +
		`","digest":"` + sha(manifest) + `","size":` + fmt.Sprint(len(manifest)) +
		`,"platform":{"architecture":"s390x","os":"linux"}}]}`
	documents := map[string][2]string{
		"/v2/pkg/distro/manifests/v1":               {manifestType, manifest},
		"/v2/pkg/distro/manifests/" + sha(manifest): {manifestType, manifest},
		"/v2/pkg/distro/manifests/other-arch":       {indexType, index},
		"/v2/pkg/distro/manifests/" + sha(index):    {indexType, index},
	}

	requests = &atomic.Int32{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if user, pass, ok := r.BasicAuth(); !ok || user != "puller" || pass != "hunter2" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		doc, ok := documents[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", doc[0])
		w.Header().Set("Docker-Content-Digest", sha(doc[1]))
		w.Header().Set("Content-Length", fmt.Sprint(len(doc[1])))
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(doc[1])) //nolint:errcheck // a test server
		}
	}))
	t.Cleanup(server.Close)

	host = strings.TrimPrefix(server.URL, "https://")
	caBundle = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	dockerConfig = []byte(`{"auths":{"` + host + `":{"username":"puller","password":"hunter2"}}}`)
	return host, caBundle, dockerConfig, requests
}

func TestResolveDigest(t *testing.T) {
	host, caBundle, dockerConfig, requests := testRegistry(t)
	manifestDigest := sha(`{"schemaVersion":2,"mediaType":"` + manifestType + `","config":{},"layers":[]}`)
	opts := ResolveOptions{
		Architecture: "amd64",
		CABundle:     caBundle,
		DockerConfig: dockerConfig,
	}

	tests := []struct {
		name       string
		source     string
		opts       ResolveOptions
		wantPinned string
		wantDigest string
		wantErr    bool
		offline    bool
	}{
		{
			name:       "a tag is pinned to the manifest it names",
			source:     "oci://" + host + "/pkg/distro:v1",
			opts:       opts,
			wantPinned: "oci://" + host + "/pkg/distro@" + manifestDigest,
			wantDigest: manifestDigest,
		},
		{
			name:       "a package for one other architecture resolves to its only manifest, as the pull would",
			source:     "oci://" + host + "/pkg/distro:other-arch",
			opts:       opts,
			wantPinned: "oci://" + host + "/pkg/distro@" + manifestDigest,
			wantDigest: manifestDigest,
		},
		{
			name:       "a reference that names a digest is not looked up",
			source:     "oci://" + host + "/pkg/distro@sha256:feed",
			opts:       opts,
			wantPinned: "oci://" + host + "/pkg/distro@sha256:feed",
			wantDigest: "sha256:feed",
			offline:    true,
		},
		{
			name:       "a source that is not a registry is left alone",
			source:     "/var/lib/packages/distro.tar.zst",
			opts:       opts,
			wantPinned: "/var/lib/packages/distro.tar.zst",
			offline:    true,
		},
		{
			name:   "no credentials for the registry is a failure, not a fallback",
			source: "oci://" + host + "/pkg/distro:v1",
			opts: ResolveOptions{
				Architecture: "amd64",
				CABundle:     caBundle,
			},
			wantErr: true,
		},
		{
			name:   "a certificate nothing vouches for is refused",
			source: "oci://" + host + "/pkg/distro:v1",
			opts: ResolveOptions{
				Architecture: "amd64",
				DockerConfig: dockerConfig,
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Somewhere with no Docker configuration, so a resolution that authenticates did so
			// from the payload it was handed.
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			before := requests.Load()

			pinned, digest, err := ResolveDigest(t.Context(), tt.source, tt.opts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ResolveDigest() error = %v, wantErr %v", err, tt.wantErr)
			}
			if pinned != tt.wantPinned || digest != tt.wantDigest {
				t.Errorf("ResolveDigest() = %q, %q; want %q, %q", pinned, digest, tt.wantPinned, tt.wantDigest)
			}
			if tt.offline && requests.Load() != before {
				t.Error("the registry was asked about a reference that needed no resolving")
			}
		})
	}
}
