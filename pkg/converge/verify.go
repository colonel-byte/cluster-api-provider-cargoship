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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/colonel-byte/cargoship/config"
	"github.com/colonel-byte/cargoship/pkg/coci"
	pkglayout "github.com/colonel-byte/cargoship/pkg/packager/layout"
	"github.com/colonel-byte/cargoship/pkg/signing"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/zarf-dev/zarf/src/pkg/oci/spec"
)

// maxMetadataSize bounds what verifying a package may fetch into the controller. The three files
// are text, and the registry that names their size has not been trusted yet.
const maxMetadataSize = 64 << 20

// buildScratch matches what cargoship v0.49.3 and older could sign and never publish: files a build
// hashed into checksums.txt and then deleted. Nothing in a package is read from such a path, and
// cargoship's own check when it pulls the package accepts the same ones.
var buildScratch = regexp.MustCompile(`^([0-9]+|` + config.ImagesDir + `/` + pkglayout.IngestDir + `)/`)

// VerifyPackage checks the package source names against a Cosign public key, without pulling it.
//
// A package's signature covers distro.yaml, which holds the hash of checksums.txt, which holds
// the hash of every other file. So those two and the signature are all that is fetched, and what
// the rest of the package holds is read off the manifest: a layer's digest is its file's hash.
//
// It does not replace the check cargoship makes when the package is pulled. That one reads the
// bytes; this one says no before there is a pod to pull them.
//
// A source that is not a registry is left for the pull to verify.
func VerifyPackage(ctx context.Context, source string, signatureKey []byte, opts ResolveOptions) (err error) {
	if !strings.HasPrefix(source, ociPrefix) {
		return nil
	}

	remote, err := newRemote(ctx, source, opts)
	if err != nil {
		return err
	}
	manifest, resolveErr := remote.FetchRoot(ctx)
	if resolveErr != nil {
		// The same fallback ResolveDigest has, for a digest that names an index.
		sole, err := remote.SoleManifestDigest(ctx)
		if err != nil {
			return fmt.Errorf("unable to read the manifest of %s: %w", source, resolveErr)
		}
		if remote, err = newRemote(ctx, Pin(source, sole.String()), opts); err != nil {
			return err
		}
		if manifest, err = remote.FetchRoot(ctx); err != nil {
			return fmt.Errorf("unable to read the manifest of %s: %w", source, err)
		}
	}

	var metadata []ocispec.Descriptor
	for _, name := range coci.PackageAlwaysPull {
		if desc := spec.LocateLayer(manifest, name); !spec.IsEmptyDescriptor(desc) {
			metadata = append(metadata, desc)
		}
	}
	if size := spec.SumDescsSize(metadata); size > maxMetadataSize {
		return fmt.Errorf("the metadata of %s is %d bytes, more than the %d a package's should be", source, size, maxMetadataSize)
	}

	dir, err := os.MkdirTemp(config.CommonOptions.TempDirectory, "verify-*")
	if err != nil {
		return fmt.Errorf("unable to create a directory to verify the package in: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if _, err := remote.PullDistro(ctx, dir, 0, metadata...); err != nil {
		return fmt.Errorf("unable to fetch the metadata of %s: %w", source, err)
	}

	keyPath, removeKey, err := writeSignatureKey(signatureKey)
	if err != nil {
		return err
	}
	defer removeKey()
	verify := signing.DefaultVerifyBlobOptions()
	verify.Key = keyPath

	// The loader the pull uses, so the two cannot disagree about what a good signature is. It
	// checks distro.yaml against checksums.txt too.
	layout, err := pkglayout.LoadFromDir(ctx, dir, pkglayout.DistroLayoutOptions{
		// Only the metadata is here. checkLayers accounts for the rest.
		Partial:              true,
		VerifyBlobOptions:    &verify,
		VerificationStrategy: pkglayout.VerifyAlways,
	})
	if err != nil {
		return err
	}

	checksums, err := os.ReadFile(filepath.Join(dir, config.Checksums)) //nolint:gosec // a directory made above
	if err != nil {
		return fmt.Errorf("unable to read %s: %w", config.Checksums, err)
	}
	return checkLayers(manifest, string(checksums), layout.Distro.Build.ProvenanceFiles)
}

// checkLayers compares a manifest's layers with a verified checksums.txt, both ways: a layer
// nobody signed for, and a signed file the registry's manifest leaves out.
//
// The files that vouch for the others are not in checksums.txt, and nor are the provenance files
// that distro.yaml, which is signed, lists.
func checkLayers(manifest *ocispec.Manifest, checksums string, provenance []string) error {
	signed := map[string]string{}
	for line := range strings.Lines(checksums) {
		if sum, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			signed[name] = "sha256:" + sum
		}
	}

	for _, layer := range manifest.Layers {
		name := layer.Annotations[ocispec.AnnotationTitle]
		if slices.Contains(coci.PackageAlwaysPull, name) || slices.Contains(provenance, name) {
			continue
		}
		if signed[name] != layer.Digest.String() {
			return fmt.Errorf("signature verification failed: the package's manifest lists %q as %s, which is not what was signed", name, layer.Digest)
		}
		delete(signed, name)
	}
	for name := range signed {
		if buildScratch.MatchString(name) {
			continue
		}
		return fmt.Errorf("signature verification failed: %q was signed and is missing from the package's manifest", name)
	}
	return nil
}
