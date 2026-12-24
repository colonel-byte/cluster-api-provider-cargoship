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

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1 "github.com/colonel-byte/cluster-api-provider-cargoship/controlplane/api/v1alpha1"
	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/converge"
)

// The converge runs in a Job rather than in this process. A cargoship apply is a single blocking
// call that walks every host over SSH, takes minutes, and cannot be suspended and resumed, so a
// reconcile never calls it: it stamps a Job, returns, and the reconciles that follow observe the
// Job. See docs/agent/choice-converge-job.md, and cluster-api-addon-provider-zarf's
// internal/controller/deployjob.go, which this is ported from.
//
// Everything else the controller waits for -- a machine getting an address, SSH beginning to
// answer, the pod being scheduled -- is an ordinary requeue, and none of it has a timer. The Job
// has no activeDeadlineSeconds and no retries of its own for the same reason: the reconcile is
// what decides to run again.
const (
	// fingerprintAnnotation on a converge Job is the desired state it was stamped for.
	fingerprintAnnotation = "controlplane.cluster.x-k8s.io/converge-fingerprint"
	// absorbedAnnotation marks a finished Job whose outcome has been written to status. The Job
	// is kept, so its logs can still be read, until the next converge replaces it.
	absorbedAnnotation = "controlplane.cluster.x-k8s.io/converge-absorbed"

	// ownerAnnotation names the control plane a converge object belongs to, as namespace/name.
	// It stands in for an owner reference, which cannot cross namespaces: the Job runs in the
	// manager's namespace, not the control plane's.
	ownerAnnotation = "controlplane.cluster.x-k8s.io/converge-owner"
	// clusterNamespaceLabel tells two clusters of one name apart in the manager's namespace,
	// beside the cluster-name label: it is what `kubectl logs -l` selects a converge by.
	clusterNamespaceLabel = "controlplane.cluster.x-k8s.io/cluster-namespace"

	convergeContainer = "converge"
	specMountPath     = "/etc/cargoship/spec"
	workMountPath     = "/var/lib/cargoship"
	// nonRoot is the user the manager image runs as, and so the group the spec files are
	// readable by.
	nonRoot = 65532
)

// convergeName names the Job, and the service account, role and binding its pod runs under.
// Every control plane's converge shares the manager's namespace, so the name carries a short hash
// of the control plane's namespace and name; the name itself is cut to fit the 63 characters a
// Job's name is allowed.
func convergeName(cp *controlplanev1.CargoshipControlPlane) string {
	const suffix = "-converge"
	sum := sha256.Sum256([]byte(cp.Namespace + "/" + cp.Name))
	name := cp.Name
	if limit := 63 - len(suffix) - 9; len(name) > limit {
		name = name[:limit]
	}
	return name + "-" + hex.EncodeToString(sum[:])[:8] + suffix
}

func convergeSpecName(cp *controlplanev1.CargoshipControlPlane) string {
	return convergeName(cp) + "-spec"
}

func convergeResultName(cp *controlplanev1.CargoshipControlPlane) string {
	return convergeName(cp) + "-result"
}

// startConverge begins a converge for the fingerprint, unless one is already in flight, and
// reports where it stands.
//
// A Job already there for the same fingerprint is left alone and reported as it stands. One
// running for a different fingerprint is deleted, and this call reports StateRunning for it
// rather than starting the new one -- the next reconcile starts it, once the old pod has actually
// stopped, because two applies over the same hosts do not interleave: the second fails on
// cargoship's cluster lock. A finished one that is stale, or whose outcome has been absorbed, is
// replaced at once.
//
// spec is called only when a Job is about to be stamped, so the secret a pod mounts is never
// rewritten underneath the fingerprint its Job is annotated with, and so whatever building it
// costs -- resolving the package's digest is a registry round trip -- is paid once per converge
// rather than once per pass.
func (r *CargoshipControlPlaneReconciler) startConverge(
	ctx context.Context,
	cluster *clusterv1.Cluster,
	cp *controlplanev1.CargoshipControlPlane,
	fingerprint string,
	spec func(context.Context) (converge.Spec, error),
) (*converge.Run, error) {
	running := &converge.Run{State: converge.StateRunning}

	job := &batchv1.Job{}
	switch err := r.Get(ctx, client.ObjectKey{Namespace: r.ConvergeNamespace, Name: convergeName(cp)}, job); {
	case apierrors.IsNotFound(err):
		return running, r.stampConverge(ctx, cluster, cp, spec)
	case err != nil:
		return nil, err
	case !job.DeletionTimestamp.IsZero():
		return running, nil
	}

	state := jobState(job)
	stale := job.Annotations[fingerprintAnnotation] != fingerprint
	_, absorbed := job.Annotations[absorbedAnnotation]

	switch {
	case stale && state == converge.StateRunning:
		// Foreground, so the Job outlives its pod and the branch above holds the next converge
		// back until the apply being cancelled has let go of the hosts.
		return running, r.deleteConverge(ctx, job, metav1.DeletePropagationForeground)
	case stale || absorbed:
		if err := r.deleteConverge(ctx, job, metav1.DeletePropagationBackground); err != nil {
			return nil, err
		}
		return running, r.stampConverge(ctx, cluster, cp, spec)
	}

	report, kubeconfig, err := r.convergeReport(ctx, cp, fingerprint)
	if err != nil {
		return nil, err
	}
	switch {
	case state == converge.StateRunning:
		running.Progress = report.Progress
		return running, nil
	case report.State == converge.StateRunning || report.State == "":
		// The pod ended without saying how: evicted, out of memory, or unable to reach the API
		// server to report. Whatever it did to the fleet, the next converge finds.
		return &converge.Run{
			State: converge.StateFailed,
			Err: fmt.Errorf("the converge job %s ended without reporting an outcome; its pod's logs and status say why",
				job.Name),
		}, nil
	case state == converge.StateSucceeded && report.State != converge.StateSucceeded:
		// Not reachable while the pod exits non-zero on a failed apply, and not worth trusting
		// the exit code over the report if it ever is.
		return report.Run(nil), nil
	}
	return report.Run(kubeconfig), nil
}

// forgetConverge marks a finished converge as dealt with, so the next startConverge runs again
// rather than reporting the same outcome.
func (r *CargoshipControlPlaneReconciler) forgetConverge(ctx context.Context, cp *controlplanev1.CargoshipControlPlane) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: r.ConvergeNamespace, Name: convergeName(cp)}}
	patch := client.RawPatch(client.Merge.Type(),
		[]byte(`{"metadata":{"annotations":{"`+absorbedAnnotation+`":"true"}}}`))
	return client.IgnoreNotFound(r.Patch(ctx, job, patch))
}

// removeConverge cancels the converge for a control plane and deletes everything stamped for it.
// Nothing here carries an owner reference -- it is all in the manager's namespace -- so this is
// the only thing that cleans it up, and the finalizer holds the control plane until it has run.
func (r *CargoshipControlPlaneReconciler) removeConverge(ctx context.Context, cp *controlplanev1.CargoshipControlPlane) error {
	if err := r.cancelConverge(ctx, cp); err != nil {
		return err
	}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: r.ConvergeNamespace, Name: name}
	}
	name := convergeName(cp)
	for _, obj := range []client.Object{
		&rbacv1.RoleBinding{ObjectMeta: meta(name)},
		&rbacv1.Role{ObjectMeta: meta(name)},
		&corev1.ServiceAccount{ObjectMeta: meta(name)},
		&corev1.Secret{ObjectMeta: meta(convergeSpecName(cp))},
		&corev1.Secret{ObjectMeta: meta(convergeResultName(cp))},
	} {
		if err := client.IgnoreNotFound(r.Delete(ctx, obj)); err != nil {
			return fmt.Errorf("unable to delete the converge %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// cancelConverge stops the converge for a control plane, if there is one.
//
// It does not wait. A cancelled apply unwinds through whichever phase it was in, and the caller
// is a reconcile that should not be holding anything open.
func (r *CargoshipControlPlaneReconciler) cancelConverge(ctx context.Context, cp *controlplanev1.CargoshipControlPlane) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: r.ConvergeNamespace, Name: convergeName(cp)}}
	return client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

func (r *CargoshipControlPlaneReconciler) deleteConverge(
	ctx context.Context,
	job *batchv1.Job,
	propagation metav1.DeletionPropagation,
) error {
	// By UID, so a read from a stale cache cannot delete the Job that replaced the one it saw.
	return client.IgnoreNotFound(r.Delete(ctx, job,
		client.PropagationPolicy(propagation),
		client.Preconditions{UID: &job.UID}))
}

// jobState reads a Job's conditions. Anything that is neither complete nor failed is running,
// which includes a pod that has not been scheduled yet: that is a wait, not a failure.
func jobState(job *batchv1.Job) converge.State {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return converge.StateSucceeded
		case batchv1.JobFailed:
			return converge.StateFailed
		}
	}
	return converge.StateRunning
}

// convergeReport reads what the pod has said so far. A report for any other fingerprint is the
// run before this one's, and is the same as no report.
func (r *CargoshipControlPlaneReconciler) convergeReport(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
	fingerprint string,
) (converge.Report, []byte, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: r.ConvergeNamespace, Name: convergeResultName(cp)}
	if err := r.Get(ctx, key, secret); err != nil {
		return converge.Report{}, nil, client.IgnoreNotFound(err)
	}

	var report converge.Report
	raw := secret.Data[converge.ResultReportKey]
	if len(raw) == 0 {
		return converge.Report{}, nil, nil
	}
	// Written by a pod, so a document that does not parse is a pod that did not report rather
	// than an error to retry the reconcile on.
	if err := json.Unmarshal(raw, &report); err != nil || report.Fingerprint != fingerprint {
		return converge.Report{}, nil, nil
	}
	return report, secret.Data[converge.ResultKubeConfigKey], nil
}

// stampConverge writes what the pod needs and creates the Job.
//
// The Job is last, so a pod never starts against a spec that is not there yet, and the result is
// emptied first, so the outcome of the run before cannot be read as this one's.
func (r *CargoshipControlPlaneReconciler) stampConverge(
	ctx context.Context,
	cluster *clusterv1.Cluster,
	cp *controlplanev1.CargoshipControlPlane,
	build func(context.Context) (converge.Spec, error),
) error {
	if r.ConvergeImage == "" {
		return errors.New("no image to run the converge in: ConvergeImage is not set")
	}
	if r.ConvergeNamespace == "" {
		return errors.New("no namespace to run the converge in: ConvergeNamespace is not set")
	}
	spec, err := build(ctx)
	if err != nil {
		return err
	}
	files, err := spec.Files()
	if err != nil {
		return err
	}

	name := convergeName(cp)
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name:      name,
			Namespace: r.ConvergeNamespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: cluster.Name,
				clusterNamespaceLabel:      cp.Namespace,
			},
			// Read by controlPlaneForConverge, which is how a Job's change reaches a reconcile.
			Annotations: map[string]string{ownerAnnotation: cp.Namespace + "/" + cp.Name},
		}
	}

	// The pod's whole reach into the management cluster: one verb on one secret. It holds the
	// fleet's SSH key already, so there is nothing in that secret it could not have forged.
	role := &rbacv1.Role{
		ObjectMeta: meta(name),
		Rules: []rbacv1.PolicyRule{{
			APIGroups:     []string{""},
			Resources:     []string{"secrets"},
			ResourceNames: []string{convergeResultName(cp)},
			Verbs:         []string{"patch"},
		}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: meta(name),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: r.ConvergeNamespace}},
	}
	for _, obj := range []client.Object{&corev1.ServiceAccount{ObjectMeta: meta(name)}, role, binding} {
		if err := r.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("unable to create the converge %T: %w", obj, err)
		}
	}

	for _, secret := range []*corev1.Secret{
		{ObjectMeta: meta(convergeSpecName(cp)), Data: files},
		{ObjectMeta: meta(convergeResultName(cp))},
	} {
		if err := r.Create(ctx, secret); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("unable to create the secret %s: %w", secret.Name, err)
			}
			if err := r.Update(ctx, secret); err != nil {
				return fmt.Errorf("unable to update the secret %s: %w", secret.Name, err)
			}
		}
	}

	job := r.convergeJob(cp, meta(name), spec.Fingerprint)
	// Already there means a cache that has not caught up with the pass that created it.
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		if apierrors.IsInvalid(err) {
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "ConvergeJobInvalid", err.Error())
		}
		return fmt.Errorf("unable to create the converge job: %w", err)
	}
	return nil
}

func (r *CargoshipControlPlaneReconciler) convergeJob(
	cp *controlplanev1.CargoshipControlPlane,
	meta metav1.ObjectMeta,
	fingerprint string,
) *batchv1.Job {
	meta.Annotations[fingerprintAnnotation] = fingerprint

	return &batchv1.Job{
		ObjectMeta: meta,
		Spec: batchv1.JobSpec{
			// The retry owner is the reconcile, which rebuilds the inventory before it runs
			// again; a pod restarted by the Job controller would converge a stale one.
			BackoffLimit: ptr.To(int32(0)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: meta.Labels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: meta.Name,
					Affinity:           convergeAffinity(),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						FSGroup:        ptr.To(int64(nonRoot)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:      convergeContainer,
						Image:     r.ConvergeImage,
						Resources: convergeResources(cp),
						Args: []string{
							"converge",
							"--spec=" + specMountPath,
							"--namespace=" + r.ConvergeNamespace,
							"--result-secret=" + convergeResultName(cp),
							"--cache-path=" + workMountPath + "/cache",
							"--temp-path=" + workMountPath + "/tmp",
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							ReadOnlyRootFilesystem:   ptr.To(true),
							RunAsNonRoot:             ptr.To(true),
							RunAsUser:                ptr.To(int64(nonRoot)),
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "spec", MountPath: specMountPath, ReadOnly: true},
							{Name: "cargoship", MountPath: workMountPath},
							{Name: "ssh", MountPath: "/home/nonroot/.ssh"},
						},
					}},
					Volumes: []corev1.Volume{
						{
							Name: "spec",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName:  convergeSpecName(cp),
								DefaultMode: ptr.To(int32(0o440)),
							}},
						},
						{
							// The blob cache and the extracted package. One extracted package is
							// as large as the package, hence the limit.
							Name: "cargoship",
							VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
								SizeLimit: ptr.To(resource.MustParse("20Gi")),
							}},
						},
						{Name: "ssh", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
}

// convergeResources is what the control plane asks for, or requests without limits: a request is
// what lets the scheduler see that a converge is heavy, and no one limit suits every package.
func convergeResources(cp *controlplanev1.CargoshipControlPlane) corev1.ResourceRequirements {
	if res := cp.Spec.ConvergeJob.Resources; len(res.Requests) > 0 || len(res.Limits) > 0 {
		return res
	}
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("512Mi"),
	}}
}

// convergeAffinity prefers a node no other converge is on, because one fleet's uploads can fill a
// node's network interface. Preferred and not required: with fewer nodes than converges, a
// required rule would hold a fleet back until another one finished.
func convergeAffinity() *corev1.Affinity {
	return &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				TopologyKey: corev1.LabelHostname,
				// Any converge rather than this cluster's, which only ever has one.
				LabelSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      clusterNamespaceLabel,
					Operator: metav1.LabelSelectorOpExists,
				}}},
			},
		}},
	}}
}

// controlPlaneForConverge maps a converge Job to the control plane it was stamped for.
func controlPlaneForConverge(_ context.Context, obj client.Object) []ctrl.Request {
	namespace, name, ok := strings.Cut(obj.GetAnnotations()[ownerAnnotation], "/")
	if !ok {
		return nil
	}
	return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}}
}
