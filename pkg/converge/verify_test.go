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
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colonel-byte/cargoship/config"
	pkglayout "github.com/colonel-byte/cargoship/pkg/packager/layout"
	"github.com/colonel-byte/cargoship/pkg/signing"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/cosign/v3/pkg/cosign"
)

const packageFile = "files/0/k3s"

// signingKey is a Cosign keypair: the path of the private half, and the public half.
func signingKey(t *testing.T) (keyPath string, public []byte) {
	t.Helper()

	keys, err := cosign.GenerateKeyPair(func(bool) ([]byte, error) { return []byte("pw"), nil })
	if err != nil {
		t.Fatalf("generating a cosign key: %v", err)
	}
	keyPath = filepath.Join(t.TempDir(), "cosign.key")
	if err := os.WriteFile(keyPath, keys.PrivateBytes, 0o600); err != nil {
		t.Fatalf("writing the cosign key: %v", err)
	}
	return keyPath, keys.PublicBytes
}

// builtPackage is a package as cargoship lays one out, signed with keyPath unless that is empty.
func builtPackage(t *testing.T, keyPath string) *pkglayout.DistroLayout {
	t.Helper()

	dir := t.TempDir()
	write := func(name, content string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("creating the directory of %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	binary := "the engine binary"
	sum := strings.TrimPrefix(sha(binary), "sha256:")
	// The last two are files cargoship signed and did not ship; see buildScratch.
	checksums := sum + " " + packageFile + "\n" + sum + " 0/bin/k3s\n" + sum + " images/ingest/blob\n"
	write(packageFile, binary)
	write(config.Checksums, checksums)
	write(config.DistroYAML, fmt.Sprintf(`apiVersion: colonel-byte.dev/v1alpha1
kind: Distro
metadata:
  name: k3s
  version: 1.34.1
  architecture: amd64
  aggregateChecksum: %s
spec:
  type: k3s
`, strings.TrimPrefix(sha(checksums), "sha256:")))

	layout, err := pkglayout.LoadFromDir(t.Context(), dir, pkglayout.DistroLayoutOptions{
		VerificationStrategy: pkglayout.VerifyNever,
	})
	if err != nil {
		t.Fatalf("loading the package: %v", err)
	}
	if keyPath != "" {
		opts := pkglayout.SignOptions{SignBlobOptions: signing.DefaultSignBlobOptions()}
		opts.Key = keyPath
		opts.Password = "pw"
		if err := layout.SignPackage(t.Context(), opts); err != nil {
			t.Fatalf("signing the package: %v", err)
		}
	}
	return layout
}

// TestVerifyPackage serves real packages from a registry, with the manifest changed the ways a
// registry that is not to be trusted could change it.
func TestVerifyPackage(t *testing.T) {
	previous := config.CommonOptions.TempDirectory
	config.CommonOptions.TempDirectory = t.TempDir()
	t.Cleanup(func() { config.CommonOptions.TempDirectory = previous })

	keyPath, public := signingKey(t)
	_, otherPublic := signingKey(t)
	other := []byte("something nobody signed")

	tests := []struct {
		name    string
		signKey string
		public  []byte
		change  func(*ocispec.Manifest)
		wantErr string
	}{
		{
			name:    "a package its key signed is accepted",
			signKey: keyPath,
			public:  public,
		},
		{
			name:    "another key is refused",
			signKey: keyPath,
			public:  otherPublic,
			wantErr: "signature verification failed",
		},
		{
			name:    "an unsigned package is refused",
			public:  public,
			wantErr: "the package is not signed",
		},
		{
			name:    "a file swapped for another is refused",
			signKey: keyPath,
			public:  public,
			change: func(m *ocispec.Manifest) {
				swapLayer(m, packageFile, other)
			},
			wantErr: "not what was signed",
		},
		{
			name:    "a file added to the package is refused",
			signKey: keyPath,
			public:  public,
			change: func(m *ocispec.Manifest) {
				m.Layers = append(m.Layers, ocispec.Descriptor{
					MediaType:   m.Layers[0].MediaType,
					Digest:      digest.FromBytes(other),
					Size:        int64(len(other)),
					Annotations: map[string]string{ocispec.AnnotationTitle: "files/1/extra"},
				})
			},
			wantErr: "not what was signed",
		},
		{
			name:    "a file left out of the package is refused",
			signKey: keyPath,
			public:  public,
			change: func(m *ocispec.Manifest) {
				kept := m.Layers[:0]
				for _, layer := range m.Layers {
					if layer.Annotations[ocispec.AnnotationTitle] != packageFile {
						kept = append(kept, layer)
					}
				}
				m.Layers = kept
			},
			wantErr: "missing from the package's manifest",
		},
		{
			name:    "a checksums file swapped for another is refused",
			signKey: keyPath,
			public:  public,
			change: func(m *ocispec.Manifest) {
				swapLayer(m, config.Checksums, other)
			},
			wantErr: "expected sha256",
		},
		{
			name:    "metadata too large to be a package's is not fetched",
			signKey: keyPath,
			public:  public,
			change: func(m *ocispec.Manifest) {
				for i := range m.Layers {
					if m.Layers[i].Annotations[ocispec.AnnotationTitle] == config.Checksums {
						m.Layers[i].Size = maxMetadataSize + 1
					}
				}
			},
			wantErr: "more than the",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layout := builtPackage(t, tt.signKey)
			blob := func(d digest.Digest) ([]byte, bool) {
				if d == digest.FromBytes(other) {
					return other, true
				}
				rc, err := layout.Fetch(t.Context(), ocispec.Descriptor{Digest: d})
				if err != nil {
					return nil, false
				}
				defer rc.Close() //nolint:errcheck // a test file
				b, err := io.ReadAll(rc)
				return b, err == nil
			}

			raw, ok := blob(digest.Digest(layout.Digest()))
			if !ok {
				t.Fatal("the package has no manifest")
			}
			if tt.change != nil {
				var manifest ocispec.Manifest
				if err := json.Unmarshal(raw, &manifest); err != nil {
					t.Fatalf("reading the manifest: %v", err)
				}
				tt.change(&manifest)
				var err error
				if raw, err = json.Marshal(manifest); err != nil {
					t.Fatalf("writing the manifest: %v", err)
				}
			}
			root := digest.FromBytes(raw)

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				d := digest.Digest(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
				if d == digest.FromString("the engine binary") {
					t.Error("fetched a file of the package, want its metadata only")
				}
				body, found := raw, d == root
				if found {
					w.Header().Set("Content-Type", manifestType)
				} else if body, found = blob(d); !found {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Docker-Content-Digest", d.String())
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				if r.Method != http.MethodHead {
					_, _ = w.Write(body) //nolint:errcheck // a test server
				}
			}))
			defer server.Close()

			source := "oci://" + strings.TrimPrefix(server.URL, "https://") + "/pkg/k3s@" + root.String()
			err := VerifyPackage(t.Context(), source, tt.public, ResolveOptions{
				Architecture: "amd64",
				CABundle:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
			})
			if tt.wantErr == "" && err != nil {
				t.Fatalf("VerifyPackage() error = %v, want none", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("VerifyPackage() error = %v, want one containing %q", err, tt.wantErr)
			}

			left, err := os.ReadDir(config.CommonOptions.TempDirectory)
			if err != nil {
				t.Fatalf("reading the temp directory: %v", err)
			}
			if len(left) != 0 {
				t.Errorf("left %d entries in the temp directory, want none", len(left))
			}
		})
	}
}

// swapLayer points the layer titled name at other content.
func swapLayer(m *ocispec.Manifest, name string, content []byte) {
	for i := range m.Layers {
		if m.Layers[i].Annotations[ocispec.AnnotationTitle] == name {
			m.Layers[i].Digest = digest.FromBytes(content)
			m.Layers[i].Size = int64(len(content))
		}
	}
}
