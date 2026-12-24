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
	"encoding/json"
	"fmt"
	"strings"

	"github.com/colonel-byte/cargoship/config"
	"github.com/colonel-byte/cargoship/pkg/coci"
	"github.com/colonel-byte/cargoship/pkg/images"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	oci "github.com/zarf-dev/zarf/src/pkg/oci/v2"
)

const ociPrefix = "oci://"

// ResolveOptions are how a registry is reached to resolve a reference. They are the subset of
// Options a pull reads, plus the credentials, so that what resolves a reference and what pulls it
// talk to the registry the same way.
type ResolveOptions struct {
	// Architecture is the package architecture to resolve. Empty takes this process's own, and
	// failing that the package's sole one -- which is what the pull does.
	Architecture string
	// CABundle is trusted in addition to the system roots.
	CABundle []byte
	// InsecureSkipTLSVerify accepts the registry's certificate without verifying it.
	InsecureSkipTLSVerify bool
	// DockerConfig is a dockerconfigjson payload to authenticate with. Empty is anonymous, and
	// never this process's own Docker configuration: that file holds every control plane's
	// credentials, and falling back to it would resolve one cluster's reference with another's.
	DockerConfig []byte
}

// ResolveDigest pins a package reference to the digest it names right now, and returns the
// pinned reference and the digest.
//
// It is the first step of cargoship's own pull, without the pull: one manifest resolution, and
// for a package that does not match the architecture, one index read. The digest is the
// manifest's rather than the multi-architecture index's, so the pinned reference names one
// package whatever architecture later asks for it.
//
// A reference that already names a digest, and a source that is not a registry at all, are
// returned as given without talking to anything.
func ResolveDigest(ctx context.Context, source string, opts ResolveOptions) (pinned, digest string, err error) {
	if !strings.HasPrefix(source, ociPrefix) {
		return source, "", nil
	}
	if at := strings.LastIndex(source, "@"); at >= 0 && at < len(source)-1 {
		return source, source[at+1:], nil
	}

	remote, err := newRemote(ctx, source, opts)
	if err != nil {
		return "", "", err
	}

	desc, resolveErr := remote.ResolveRoot(ctx)
	if resolveErr == nil {
		return coci.PinReference(source, desc.Digest.String()), desc.Digest.String(), nil
	}
	// Nothing in the index matches the architecture. A package published for one architecture
	// holds a single manifest, and the pull takes it; so does this, or the two would disagree
	// about what the reference names.
	sole, err := remote.SoleManifestDigest(ctx)
	if err != nil {
		return "", "", fmt.Errorf("unable to resolve %s for architecture %s: %w", source, config.GetArch(opts.Architecture), resolveErr)
	}
	return coci.PinReference(source, sole.String()), sole.String(), nil
}

// newRemote opens source with the credentials and certificates opts carries.
func newRemote(ctx context.Context, source string, opts ResolveOptions) (*coci.Remote, error) {
	creds, err := credentialFunc(opts.DockerConfig)
	if err != nil {
		return nil, err
	}
	remoteOpts := oci.RemoteOptions{
		InsecureSkipTLSVerify: opts.InsecureSkipTLSVerify,
		CredentialFunc:        creds,
	}
	if len(opts.CABundle) > 0 {
		transport, err := images.Transport(images.ClientOptions{CABundle: opts.CABundle})
		if err != nil {
			return nil, err
		}
		remoteOpts.Transport = transport
	}
	return coci.NewRemote(ctx, source, coci.PlatformForArch(config.GetArch(opts.Architecture)), remoteOpts)
}

// Pin is source naming digest in place of whatever tag it carried.
func Pin(source, digest string) string {
	return coci.PinReference(source, digest)
}

// credentialFunc answers a registry's challenge from a dockerconfigjson payload, and with no
// credentials for a registry the payload does not name.
func credentialFunc(payload []byte) (credentials.CredentialFunc, error) {
	var cfg dockerConfig
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &cfg); err != nil {
			return nil, fmt.Errorf("unable to read the pull secret: %w", err)
		}
	}

	byHost := map[string]credentials.Credential{}
	for key, entry := range cfg.Auths {
		creds, err := entry.credentials()
		if err != nil {
			return nil, fmt.Errorf("pull secret entry %s: %w", key, err)
		}
		byHost[normalizeRegistryHost(key)] = credentials.Credential{
			Username:     creds.Username,
			Password:     creds.Password,
			RefreshToken: creds.Token,
		}
	}
	return func(_ context.Context, resource properties.Resource) (credentials.Credential, error) {
		return byHost[normalizeRegistryHost(resource.Registry)], nil
	}, nil
}
