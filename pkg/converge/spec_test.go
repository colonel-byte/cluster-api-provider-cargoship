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
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/colonel-byte/cargoship/api/colonel-byte.dev/v1alpha1/cluster"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// TestSpecRoundTrip is the contract between the controller and the pod: what LoadSpec builds
// from the files has to be the inventory the controller built, with the one thing rig refuses to
// serialize -- the key -- attached again.
func TestSpecRoundTrip(t *testing.T) {
	t.Parallel()

	config := cluster.Config{
		Values: map[string]any{"replicas": uint64(3)},
		Registries: []cluster.Registries{
			{
				Name:           "registry.example",
				Authentication: cluster.RegistryAuth{Username: "puller", Password: "hunter2"},
			},
		},
	}
	controller := machine("cp-0", true, "", internal("10.0.0.10"), external("203.0.113.10"))
	controller.Spec.ProviderID = "test://cp-0"
	inv, err := BuildInventory(Input{
		ClusterName:   "fleet",
		Endpoint:      "10.0.0.10",
		ClusterConfig: config,
		SSH: SSHParams{
			User:       "cargoship",
			Port:       2222,
			PrivateKey: testKey(t),
		},
		Machines: []*clusterv1.Machine{
			controller,
			machine("worker-0", false, "md-0", external("203.0.113.20")),
		},
	})
	if err != nil {
		t.Fatalf("BuildInventory: %v", err)
	}

	want := Spec{
		Fingerprint: "abc123",
		Inventory:   inv,
		Options: Options{
			Source:       "oci://registry.example/distro@sha256:feed",
			CABundle:     []byte("ca"),
			SignatureKey: []byte("pub"),
			Concurrency:  4,
			ModifyHosts:  true,
			Timeout:      90 * time.Second,
		},
		DockerConfig: []byte(`{"auths":{}}`),
	}
	files, err := want.Files()
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	got, err := LoadSpec(t.Context(), files)
	if err != nil {
		t.Fatalf("LoadSpec: %v\n%s", err, files[SpecClusterKey])
	}

	if got.Fingerprint != want.Fingerprint {
		t.Errorf("fingerprint = %q, want %q", got.Fingerprint, want.Fingerprint)
	}
	if !reflect.DeepEqual(got.Options, want.Options) {
		t.Errorf("options = %+v, want %+v", got.Options, want.Options)
	}
	if string(got.DockerConfig) != string(want.DockerConfig) {
		t.Errorf("docker config = %q, want %q", got.DockerConfig, want.DockerConfig)
	}

	gotCluster, wantCluster := got.Inventory.Cluster, inv.Cluster
	if gotCluster.Metadata.Name != "fleet" || gotCluster.Spec.Config.LoadBalancer != "10.0.0.10" {
		t.Errorf("cluster = %q behind %q, want fleet behind 10.0.0.10",
			gotCluster.Metadata.Name, gotCluster.Spec.Config.LoadBalancer)
	}
	if !reflect.DeepEqual(gotCluster.Spec.Config.Values, wantCluster.Spec.Config.Values) {
		t.Errorf("values = %#v, want %#v", gotCluster.Spec.Config.Values, wantCluster.Spec.Config.Values)
	}
	if !reflect.DeepEqual(gotCluster.Spec.Config.Registries, wantCluster.Spec.Config.Registries) {
		t.Errorf("registries = %+v, want %+v", gotCluster.Spec.Config.Registries, wantCluster.Spec.Config.Registries)
	}
	if len(got.Inventory.Hosts) != len(inv.Hosts) {
		t.Fatalf("hosts = %d, want %d\n%s", len(got.Inventory.Hosts), len(inv.Hosts), files[SpecClusterKey])
	}
	for i, wantHost := range inv.Hosts {
		gotHost := got.Inventory.Hosts[i]
		if gotHost.Address != wantHost.Address || gotHost.Role != wantHost.Role {
			t.Errorf("host %d = %s/%s, want %s/%s", i, gotHost.Address, gotHost.Role, wantHost.Address, wantHost.Role)
		}
		g, w := gotHost.Host, wantHost.Host
		if g.Profile != w.Profile || g.PrivateAddress != w.PrivateAddress || g.Engine.ProviderID != w.Engine.ProviderID {
			t.Errorf("host %d = %s/%s/%s, want %s/%s/%s", i,
				g.Profile, g.PrivateAddress, g.Engine.ProviderID,
				w.Profile, w.PrivateAddress, w.Engine.ProviderID)
		}
		gs, ws := g.ConnectionConfig.SSH, w.ConnectionConfig.SSH
		if gs.User != ws.User || gs.Port != ws.Port || gs.IgnoreSSHConfig != ws.IgnoreSSHConfig ||
			!reflect.DeepEqual(gs.SSHConfigOptions, ws.SSHConfigOptions) {
			t.Errorf("host %d ssh = %+v, want %+v", i, gs, ws)
		}
		if len(gs.AuthMethods) == 0 {
			t.Errorf("host %d came back with no ssh key attached", i)
		}
	}
}

func TestReportRoundTrip(t *testing.T) {
	t.Parallel()

	errTest := errors.New("the leader refused ssh")
	failed := NewReport("abc123", nil, errTest).Run(nil)
	if failed.State != StateFailed || failed.Err == nil || failed.Err.Error() != errTest.Error() {
		t.Errorf("a failed apply reported %s (%v)", failed.State, failed.Err)
	}

	ok := NewReport("abc123", &Run{}, nil).Run([]byte("kubeconfig"))
	if ok.State != StateSucceeded || ok.Err != nil || string(ok.KubeConfig) != "kubeconfig" {
		t.Errorf("a successful apply reported %s (%v) with kubeconfig %q", ok.State, ok.Err, ok.KubeConfig)
	}
}
