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
	"errors"
	"fmt"
	"time"

	"github.com/colonel-byte/cargoship/api/colonel-byte.dev/v1alpha1/cluster"
	"github.com/colonel-byte/cargoship/pkg/phase"
	goyaml "github.com/goccy/go-yaml"
	rigssh "github.com/k0sproject/rig/v2/protocol/ssh"

	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/dockerconfig"
)

// State is where a converge has got to.
type State string

const (
	// StateRunning means the apply is in flight.
	StateRunning State = "Running"
	// StateSucceeded means the apply returned without error.
	StateSucceeded State = "Succeeded"
	// StateFailed means the apply returned an error, or was cancelled.
	StateFailed State = "Failed"
)

// Run is one converge, as the apply returns it and as a reconcile observes it.
type Run struct {
	// State is where it has got to.
	State State
	// Err is why it failed, when it did.
	Err error
	// Result is cargoship's own account of the run. Only the process that ran the apply has it;
	// a reconcile reads Hosts and Changed, which are what survives the trip back from the pod.
	Result phase.RunResult
	// Hosts is what the run did to each host, and Changed whether it changed anything at all.
	Hosts   []phase.HostSummary
	Changed bool
	// Progress is the phase the apply is on. It is the only thing that distinguishes one minute
	// of StateRunning from the next, so it is what a condition message on a converging resource
	// is written from. Zero before the apply enters its first phase.
	Progress Progress
	// KubeConfig is the admin credentials the apply built.
	KubeConfig []byte
}

// Progress is the phase an apply is on: cargoship's phase.Progress without the fields that do
// not serialize.
type Progress struct {
	Phase string `json:"phase,omitempty"`
	Index int    `json:"index,omitempty"`
	Total int    `json:"total,omitempty"`
}

// The files a converge is handed, and the ones it hands back. They are the keys of two secrets:
// the spec the controller writes and the pod mounts, and the result the pod patches and the
// controller reads. See docs/agent/choice-converge-job.md.
const (
	SpecClusterKey      = "cluster.yaml"
	SpecOptionsKey      = "options.json"
	SpecSSHKeyKey       = "ssh-privatekey"
	SpecDockerConfigKey = "config.json"

	ResultReportKey     = "report.json"
	ResultKubeConfigKey = "kubeconfig"
)

// Spec is everything one converge needs, in the form that crosses from the controller to the pod
// that runs it.
type Spec struct {
	// Fingerprint is the desired state this converge is for. The pod only echoes it into its
	// report, which is how the controller tells this run's result from the one before it.
	Fingerprint string
	// Inventory is the fleet, with the SSH key it is reached with.
	Inventory *Inventory
	// Options tune the apply.
	Options Options
	// DockerConfig is the dockerconfigjson payload the package pull authenticates with. Empty
	// pulls anonymously.
	DockerConfig []byte
}

type specOptions struct {
	Fingerprint string  `json:"fingerprint"`
	Options     Options `json:"options"`
}

// Files renders the spec as the data of a secret.
//
// The SSH key is its own file because rig keeps it out of every serialized form of a host -- see
// docs/agent/choice-in-memory-ssh-key.md -- and the registry credentials ApplyRegistryAuth put
// into the cluster config are written in the clear, which is why the only carrier for these files
// is a secret.
func (s Spec) Files() (map[string][]byte, error) {
	// goccy/go-yaml, as cargoship's own parser uses: it honours the json tags the cluster types
	// carry, where yaml.v3 would walk into a host's runtime state and panic on a func.
	clusterYAML, err := goyaml.Marshal(s.Inventory.Cluster)
	if err != nil {
		return nil, fmt.Errorf("unable to serialize the inventory: %w", err)
	}
	options, err := json.Marshal(specOptions{Fingerprint: s.Fingerprint, Options: s.Options})
	if err != nil {
		return nil, fmt.Errorf("unable to serialize the apply options: %w", err)
	}

	files := map[string][]byte{
		SpecClusterKey: clusterYAML,
		SpecOptionsKey: options,
		SpecSSHKeyKey:  s.Inventory.SSHKey,
	}
	if len(s.DockerConfig) > 0 {
		files[SpecDockerConfigKey] = s.DockerConfig
	}
	return files, nil
}

// LoadSpec is Files in reverse, with the SSH key attached to every host again.
func LoadSpec(ctx context.Context, files map[string][]byte) (*Spec, error) {
	var options specOptions
	if err := json.Unmarshal(files[SpecOptionsKey], &options); err != nil {
		return nil, fmt.Errorf("unable to read %s: %w", SpecOptionsKey, err)
	}

	parsed, err := cluster.Parse(ctx, files[SpecClusterKey])
	if err != nil {
		return nil, fmt.Errorf("unable to read %s: %w", SpecClusterKey, err)
	}
	if len(parsed.Spec.Hosts) == 0 {
		return nil, fmt.Errorf("%s names no hosts", SpecClusterKey)
	}

	key := files[SpecSSHKeyKey]
	authMethods, err := rigssh.ParseSSHPrivateKey(key, nil)
	if err != nil {
		return nil, fmt.Errorf("unable to use the ssh private key: %w", err)
	}

	inv := &Inventory{Cluster: parsed, SSHKey: key}
	for _, host := range parsed.Spec.Hosts {
		if host.ConnectionConfig.SSH == nil {
			return nil, fmt.Errorf("%s holds a host with no ssh connection", SpecClusterKey)
		}
		host.ConnectionConfig.SSH.AuthMethods = authMethods
		inv.Hosts = append(inv.Hosts, Host{
			Host:    host,
			Address: host.ConnectionConfig.SSH.Address,
			Role:    host.Role,
		})
	}

	return &Spec{
		Fingerprint:  options.Fingerprint,
		Inventory:    inv,
		Options:      options.Options,
		DockerConfig: files[SpecDockerConfigKey],
	}, nil
}

// Report is what a converge says about itself while it runs and when it ends. It is the part of
// a Run that serializes; the kubeconfig travels beside it rather than in it.
type Report struct {
	Fingerprint string              `json:"fingerprint"`
	State       State               `json:"state"`
	Error       string              `json:"error,omitempty"`
	Hosts       []phase.HostSummary `json:"hosts,omitempty"`
	Changed     bool                `json:"changed,omitempty"`
	Progress    Progress            `json:"progress,omitempty"`
}

// NewReport is the report of a finished apply.
func NewReport(fingerprint string, run *Run, err error) Report {
	report := Report{Fingerprint: fingerprint, State: StateSucceeded}
	if run != nil {
		report.Hosts = run.Result.HostSummaries()
		report.Changed = run.Result.Changed()
	}
	if err != nil {
		report.State = StateFailed
		report.Error = err.Error()
	}
	return report
}

// Data is the report as the data of the result secret. The kubeconfig is left out when there is
// none, so a progress report does not erase anything.
func (r Report) Data(kubeconfig []byte) (map[string][]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("unable to serialize the report: %w", err)
	}
	data := map[string][]byte{ResultReportKey: raw}
	if len(kubeconfig) > 0 {
		data[ResultKubeConfigKey] = kubeconfig
	}
	return data, nil
}

// Run is the report as a reconcile reads it.
func (r Report) Run(kubeconfig []byte) *Run {
	run := &Run{
		State:      r.State,
		Hosts:      r.Hosts,
		Changed:    r.Changed,
		Progress:   r.Progress,
		KubeConfig: kubeconfig,
	}
	if r.Error != "" {
		run.Err = errors.New(r.Error)
	}
	return run
}

// PublishFunc delivers a report, and the kubeconfig with the last one of a run that succeeded.
type PublishFunc func(ctx context.Context, report Report, kubeconfig []byte) error

// progressInterval is how often a running converge looks at which phase it is on. It bounds
// nothing: it is how stale a condition message may be, and a phase lasts far longer.
const progressInterval = 5 * time.Second

// RunSpec is the whole of what a converge pod does: apply the spec, publishing the phase it is on
// while it runs and the outcome when it ends.
//
// SetPaths must have been called. The returned error is the apply's, or the failure to publish
// its outcome -- either way the pod should exit non-zero, and the controller starts another.
func RunSpec(ctx context.Context, spec *Spec, publish PublishFunc) error {
	if len(spec.DockerConfig) > 0 {
		if err := dockerconfig.Merge(spec.DockerConfig); err != nil {
			return err
		}
	}

	// The sink is cargoship's exported way for a caller that is not driving an apply to ask
	// where it has got to.
	applyCtx, sink := phase.WithProgressSink(ctx)

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()

		var last Progress
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			current := sink.Current()
			progress := Progress{Phase: current.Phase, Index: current.Index, Total: current.Total}
			if progress == last {
				continue
			}
			// A report that does not arrive costs a stale condition message and nothing else,
			// and the next phase sends another.
			if publish(ctx, Report{Fingerprint: spec.Fingerprint, State: StateRunning, Progress: progress}, nil) == nil {
				last = progress
			}
		}
	}()

	run, applyErr := Apply(applyCtx, spec.Inventory, spec.Options)
	close(done)
	// Waited for, so a progress report cannot land after the outcome and overwrite it.
	<-stopped

	var kubeconfig []byte
	if run != nil {
		kubeconfig = run.KubeConfig
	}
	// Not the context the apply ran under: that one is cancelled when the pod is told to stop,
	// which is exactly when the outcome is worth writing down.
	if err := publish(context.WithoutCancel(ctx), NewReport(spec.Fingerprint, run, applyErr), kubeconfig); err != nil {
		return errors.Join(applyErr, fmt.Errorf("unable to publish the outcome: %w", err))
	}
	return applyErr
}
