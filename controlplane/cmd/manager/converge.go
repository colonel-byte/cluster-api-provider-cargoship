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

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/converge"
	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/manager"
)

// managerContainer is the container the deployment runs this binary as. Named rather than indexed
// so an injected sidecar cannot change which image a converge Job inherits.
const managerContainer = "manager"

// runConverge is the converge subcommand: what a converge Job's pod runs. Files in, one secret
// patched on the way out. See controlplane/internal/controller/convergejob.go for the half that
// stamps the Job, and docs/agent/choice-converge-job.md for why there are two halves.
func runConverge(args []string) int {
	fs := flag.NewFlagSet("converge", flag.ExitOnError)
	var opts manager.Options
	opts.BindConvergeFlags(fs)
	specDir := fs.String("spec", "", "directory the converge spec secret is mounted at")
	namespace := fs.String("namespace", "", "namespace of the secret the outcome is reported to")
	resultSecret := fs.String("result-secret", "", "name of the secret the outcome is reported to")
	applyLogging := manager.SetupLogging(fs)
	_ = fs.Parse(args) //nolint:errcheck // ExitOnError: Parse does not return one
	applyLogging()

	// Cancelled on SIGTERM, which is how a Job being deleted stops an apply between phases
	// rather than having it killed mid-write.
	ctx := ctrl.SetupSignalHandler()

	if err := converge.SetPaths(converge.Paths{Cache: opts.CachePath, Temp: opts.TempPath}); err != nil {
		ctrl.Log.Error(err, "unable to prepare the cargoship cache and temp directories")
		return 1
	}
	files, err := readSpec(*specDir)
	if err != nil {
		ctrl.Log.Error(err, "unable to read the converge spec", "dir", *specDir)
		return 1
	}
	spec, err := converge.LoadSpec(ctx, files)
	if err != nil {
		ctrl.Log.Error(err, "unable to use the converge spec", "dir", *specDir)
		return 1
	}
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		ctrl.Log.Error(err, "unable to reach the management cluster")
		return 1
	}
	c, err := client.New(restConfig, client.Options{})
	if err != nil {
		ctrl.Log.Error(err, "unable to reach the management cluster")
		return 1
	}

	publish := func(ctx context.Context, report converge.Report, kubeconfig []byte) error {
		return publishReport(ctx, c, types.NamespacedName{Namespace: *namespace, Name: *resultSecret}, report, kubeconfig)
	}
	if err := converge.RunSpec(ctx, spec, publish); err != nil {
		ctrl.Log.Error(err, "converge failed")
		return 1
	}
	return 0
}

// readSpec reads a mounted secret into the map the secret was made from. The kubelet's own
// entries in the directory all begin with "..", and nothing else in it is a directory.
func readSpec(dir string) (map[string][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "..") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name())) //nolint:gosec // a name the kubelet wrote
		if err != nil {
			return nil, err
		}
		files[entry.Name()] = b
	}
	return files, nil
}

// publishReport patches the outcome into the result secret. A patch and not an update because
// patch on this one secret is the only thing the pod's service account may do.
func publishReport(
	ctx context.Context,
	c client.Client,
	key types.NamespacedName,
	report converge.Report,
	kubeconfig []byte,
) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	base := secret.DeepCopy()
	data, err := report.Data(kubeconfig)
	if err != nil {
		return err
	}
	secret.Data = data
	return c.Patch(ctx, secret, client.MergeFrom(base))
}

// containerImage returns the image the named container runs, preferring the status over the spec:
// the status carries what the kubelet actually resolved, so a converge Job runs the exact bytes
// this controller is running.
func containerImage(pod *corev1.Pod, container string) (string, error) {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == container && status.ImageID != "" && status.Image != "" {
			return status.Image, nil
		}
	}
	for _, spec := range pod.Spec.Containers {
		if spec.Name == container {
			return spec.Image, nil
		}
	}
	return "", fmt.Errorf("pod %s/%s runs no container named %q", pod.Namespace, pod.Name, container)
}

// selfImage reads the image this controller's own pod runs, which is what a converge Job runs
// when --converge-image names nothing. The pod is located through the downward-API environment
// the manager deployment sets.
func selfImage(ctx context.Context, c client.Reader, namespace, name string) (string, error) {
	if namespace == "" || name == "" {
		return "", fmt.Errorf("POD_NAMESPACE and POD_NAME are not both set, so this controller " +
			"cannot read its own image; pass --converge-image")
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pod); err != nil {
		return "", fmt.Errorf("reading this controller's own pod %s/%s: %w", namespace, name, err)
	}
	return containerImage(pod, managerContainer)
}
