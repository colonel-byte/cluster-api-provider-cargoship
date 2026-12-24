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

//go:build envtest

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/colonel-byte/cargoship/pkg/distro"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1 "github.com/colonel-byte/cluster-api-provider-cargoship/controlplane/api/v1alpha1"
	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/converge"
)

func (f *fixture) job(t *testing.T) *batchv1.Job {
	t.Helper()

	job := &batchv1.Job{}
	if err := f.c.Get(t.Context(), types.NamespacedName{Namespace: f.r.ConvergeNamespace, Name: convergeName(f.cp)}, job); err != nil {
		t.Fatalf("reading the converge job: %v", err)
	}
	return job
}

// TestConvergeJobHoldsNoTimer pins the two things about the Job that a reviewer would otherwise
// "fix": it has no deadline and no retries, because the reconcile owns both, and its pod can do
// exactly one thing to the management cluster.
func TestConvergeJobHoldsNoTimer(t *testing.T) {
	f := newFixture(t)
	f.grow(t, 1)
	f.reconcile(t)

	job := f.job(t)
	if job.Spec.ActiveDeadlineSeconds != nil || job.Spec.TTLSecondsAfterFinished != nil {
		t.Errorf("the job carries a deadline (%v) or a ttl (%v), want neither",
			job.Spec.ActiveDeadlineSeconds, job.Spec.TTLSecondsAfterFinished)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Errorf("backoffLimit = %v, want 0: the reconcile is what retries", job.Spec.BackoffLimit)
	}
	if got := job.Spec.Template.Spec.Containers[0].Image; got != f.r.ConvergeImage {
		t.Errorf("the job runs %q, want the manager's own image %q", got, f.r.ConvergeImage)
	}

	role := &rbacv1.Role{}
	if err := f.c.Get(t.Context(), types.NamespacedName{Namespace: f.r.ConvergeNamespace, Name: convergeName(f.cp)}, role); err != nil {
		t.Fatalf("reading the converge role: %v", err)
	}
	want := []rbacv1.PolicyRule{{
		APIGroups:     []string{""},
		Resources:     []string{"secrets"},
		ResourceNames: []string{convergeResultName(f.cp)},
		Verbs:         []string{"patch"},
	}}
	if len(role.Rules) != 1 || strings.Join(role.Rules[0].Verbs, ",") != "patch" ||
		strings.Join(role.Rules[0].ResourceNames, ",") != want[0].ResourceNames[0] {
		t.Errorf("the pod's role is %+v, want %+v", role.Rules, want)
	}
}

// TestConvergeStaysOutOfTheControlPlaneNamespace pins where the SSH key goes: into the manager's
// namespace and nowhere a tenant can read. Nothing there has an owner reference, so it also pins
// that deleting the control plane removes it.
func TestConvergeStaysOutOfTheControlPlaneNamespace(t *testing.T) {
	f := newFixture(t)
	f.grow(t, 1)
	f.reconcile(t)

	secrets := &corev1.SecretList{}
	if err := f.c.List(t.Context(), secrets, client.InNamespace(f.ns)); err != nil {
		t.Fatalf("listing the control plane's secrets: %v", err)
	}
	for _, s := range secrets.Items {
		if strings.Contains(s.Name, "converge") {
			t.Errorf("the secret %s is in the control plane's namespace, want it in the manager's", s.Name)
		}
	}

	got := controlPlaneForConverge(t.Context(), f.job(t))
	if len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(f.cp) {
		t.Errorf("the job maps to %v, want its control plane %s", got, client.ObjectKeyFromObject(f.cp))
	}

	if err := f.c.Delete(t.Context(), f.cp); err != nil {
		t.Fatalf("deleting the control plane: %v", err)
	}
	f.reconcile(t)

	spec := &corev1.Secret{}
	key := types.NamespacedName{Namespace: f.r.ConvergeNamespace, Name: convergeSpecName(f.cp)}
	if err := f.c.Get(t.Context(), key, spec); !apierrors.IsNotFound(err) {
		t.Errorf("reading the spec secret after the delete: %v, want it gone with the control plane", err)
	}
}

// TestReconcileCancelsAConvergeTheFleetOutgrew covers a fleet that changes mid-converge: the Job
// in flight is for a host list that is no longer the desired one, so it is deleted, and the next
// one is held back until it has actually gone -- two applies over the same hosts do not
// interleave.
func TestReconcileCancelsAConvergeTheFleetOutgrew(t *testing.T) {
	f := newFixture(t)
	f.grow(t, 1)
	f.reconcile(t)
	first := f.job(t)

	f.addWorker(t, "10.0.0.10")
	f.reconcile(t)

	cancelled := f.job(t)
	if cancelled.UID != first.UID || cancelled.DeletionTimestamp.IsZero() {
		t.Fatal("the in-flight job for the old fleet was not deleted")
	}
	if got := f.condition(t, controlplanev1.ConvergedCondition); got.Reason != "Converging" {
		t.Errorf("Converged reason = %q while the old job unwinds, want Converging", got.Reason)
	}
	// Still unwinding: another pass must not start the next one beside it.
	f.reconcile(t)
	if f.job(t).UID != first.UID {
		t.Fatal("a second converge was started before the cancelled one had gone")
	}

	f.waitForConverge(t) // the garbage collector letting the deleted job go
	f.reconcile(t)
	if f.job(t).UID == first.UID {
		t.Fatal("no new converge was started once the cancelled one had gone")
	}
	f.waitForConverge(t)
	f.reconcile(t)

	if f.converge.count() != 1 {
		t.Errorf("%d converges ran, want only the one for the fleet as it ended up", f.converge.count())
	}
	if got := len(f.converge.last(t)); got != 2 {
		t.Errorf("the converge saw %d hosts, want both", got)
	}
	if got := f.condition(t, controlplanev1.ConvergedCondition); got.Status != metav1.ConditionTrue {
		t.Errorf("Converged = %s/%s, want True", got.Status, got.Reason)
	}
}

// TestReconcileReportsAPodThatDiedSilently is the case the in-process converge could not have: a
// pod that is evicted or killed says nothing, and the Job alone only says it failed.
func TestReconcileReportsAPodThatDiedSilently(t *testing.T) {
	f := newFixture(t)
	f.grow(t, 1)
	f.reconcile(t)

	job := f.job(t)
	now := metav1.Now()
	job.Status.StartTime = &now
	for _, c := range []batchv1.JobConditionType{batchv1.JobFailureTarget, batchv1.JobFailed} {
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
			Type:               c,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: now,
		})
	}
	if err := f.c.Status().Update(t.Context(), job); err != nil {
		t.Fatalf("failing the converge job: %v", err)
	}

	f.reconcile(t)
	got := f.condition(t, controlplanev1.ConvergedCondition)
	if got.Reason != "ConvergeFailed" || !strings.Contains(got.Message, "without reporting an outcome") {
		t.Errorf("Converged = %s (%q), want ConvergeFailed naming a pod that did not report", got.Reason, got.Message)
	}

	// And it is retried, like any other failure.
	f.reconcile(t)
	f.waitForConverge(t)
	f.reconcile(t)
	if got := f.condition(t, controlplanev1.ConvergedCondition); got.Status != metav1.ConditionTrue {
		t.Errorf("Converged = %s/%s after the retry, want True", got.Status, got.Reason)
	}
}

// TestReconcilePinsThePackageWhenAConvergeStarts is the digest half of the Job's contract: the pod
// is handed the digest the controller resolved rather than the tag, and status keeps saying which
// package that was for as long as the reference is the one it came from.
func TestReconcilePinsThePackageWhenAConvergeStarts(t *testing.T) {
	f := newFixture(t)
	// A tag, where every other test here names a digest: a tag is what there is to resolve.
	f.setVersionAndPackage(t, f.cp.Spec.Version, "oci://registry.test/k3s:v1.34.1")
	f.grow(t, 1)

	var resolved int
	f.r.Resolve = func(ctx context.Context, source string, opts converge.ResolveOptions) (string, string, error) {
		resolved++
		return stubResolve(ctx, source, opts)
	}

	f.reconcile(t)
	f.waitForConverge(t)
	f.reconcile(t)

	if got := f.converge.options(t).Source; !strings.HasSuffix(got, "@"+stubDigest) {
		t.Errorf("the converge was handed %q, want the reference pinned to %s", got, stubDigest)
	}
	if got := f.cp.Status.Distro.Digest; got != stubDigest {
		t.Errorf("status.distro.digest = %q, want %s", got, stubDigest)
	}

	// A converged fleet resyncing does not ask the registry anything, and does not forget what
	// it converged to.
	f.reconcile(t)
	if resolved != 1 {
		t.Errorf("the reference was resolved %d times, want once: when the converge started", resolved)
	}
	if got := f.cp.Status.Distro.Digest; got != stubDigest {
		t.Errorf("status.distro.digest = %q after a resync, want it kept", got)
	}

	// Nor does a later converge for the same reference: a tag that has moved since must not
	// turn adding a machine into an upgrade of the fleet.
	f.addWorker(t, "10.0.0.10")
	f.reconcile(t)
	f.waitForConverge(t)
	f.reconcile(t)
	if f.converge.count() != 2 || resolved != 1 {
		t.Errorf("%d converges and %d resolutions, want a second converge and no second resolution",
			f.converge.count(), resolved)
	}
	if got := f.converge.options(t).Source; !strings.HasSuffix(got, "@"+stubDigest) {
		t.Errorf("the second converge was handed %q, want the digest the first resolved", got)
	}
}

// TestReconcileResolvesAgainForAnotherArchitecture covers a corrected spec.distro.arch: the
// recorded digest is the other architecture's manifest, and keeping it would install that one.
func TestReconcileResolvesAgainForAnotherArchitecture(t *testing.T) {
	f := newFixture(t)
	f.setVersionAndPackage(t, f.cp.Spec.Version, "oci://registry.test/k3s:v1.34.1")
	f.grow(t, 1)

	var arches []string
	f.r.Resolve = func(ctx context.Context, source string, opts converge.ResolveOptions) (string, string, error) {
		arches = append(arches, opts.Architecture)
		return stubResolve(ctx, source, opts)
	}
	f.reconcile(t)
	f.waitForConverge(t)
	f.reconcile(t)

	f.cp.Spec.Distro.Arch = "arm64"
	if err := f.c.Update(t.Context(), f.cp); err != nil {
		t.Fatalf("changing the architecture: %v", err)
	}
	f.addWorker(t, "10.0.0.10")
	f.reconcile(t)

	if len(arches) != 2 || arches[1] != "arm64" {
		t.Errorf("resolved for architectures %q, want a second resolution for arm64", arches)
	}
	if got := f.cp.Status.Distro.Arch; got != "arm64" {
		t.Errorf("status.distro.arch = %q, want arm64", got)
	}
}

func TestReconcileStartsNoConvergeForAPackageItCannotResolve(t *testing.T) {
	f := newFixture(t)
	f.setVersionAndPackage(t, f.cp.Spec.Version, "oci://registry.test/k3s:v1.34.1")
	f.grow(t, 1)
	f.r.Resolve = func(context.Context, string, converge.ResolveOptions) (string, string, error) {
		return "", "", errors.New("the registry is not answering")
	}

	_, err := f.r.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: f.ns, Name: f.cp.Name},
	})
	if err == nil {
		t.Fatal("Reconcile() error = nil, want the resolution failure")
	}
	f.refresh(t)

	if got := f.condition(t, controlplanev1.ConvergedCondition); got.Reason != "DistroUnresolved" {
		t.Errorf("Converged reason = %q, want DistroUnresolved", got.Reason)
	}
	job := &batchv1.Job{}
	if err := f.c.Get(t.Context(), types.NamespacedName{Namespace: f.r.ConvergeNamespace, Name: convergeName(f.cp)}, job); !apierrors.IsNotFound(err) {
		t.Errorf("reading the converge job: %v, want none stamped for a package nothing resolved", err)
	}
}

// TestReconcileResolvesAgainForAPackageItWasAskedToFollow is the one case a recorded digest is
// not reused: the annotation says a republished version should be installed, and a converge that
// pulled the digest from before it was republished would install nothing new and say it had.
func TestReconcileResolvesAgainForAPackageItWasAskedToFollow(t *testing.T) {
	f := newFixture(t)
	f.refresh(t)
	f.cp.Annotations = map[string]string{controlplanev1.AdoptRepublishedPackageAnnotation: "true"}
	f.cp.Spec.Distro = controlplanev1.DistroSource{
		Registry:       "registry.test",
		Name:           "k3s",
		PackageVersion: "1.36.1",
	}
	if err := f.c.Update(t.Context(), f.cp); err != nil {
		t.Fatalf("naming the package by registry and name: %v", err)
	}
	f.grow(t, 1)

	contents := "sha256:first"
	f.r.Records = func(context.Context, string, distro.ListMirroredOptions) ([]distro.MirrorRecord, error) {
		return []distro.MirrorRecord{{
			Kind:    distro.RecordKindPackage,
			Name:    "k3s",
			Version: "1.36.1",
			Digest:  contents,
		}}, nil
	}
	var resolved int
	f.r.Resolve = func(ctx context.Context, source string, opts converge.ResolveOptions) (string, string, error) {
		resolved++
		return stubResolve(ctx, source, opts)
	}

	f.reconcile(t)
	f.waitForConverge(t)
	f.reconcile(t)
	if f.converge.count() != 1 || resolved != 1 {
		t.Fatalf("%d converges and %d resolutions, want one of each", f.converge.count(), resolved)
	}

	contents = "sha256:republished"
	f.reconcile(t)
	f.waitForConverge(t)
	f.reconcile(t)
	if f.converge.count() != 2 || resolved != 2 {
		t.Errorf("%d converges and %d resolutions after the version was republished, want a second of each",
			f.converge.count(), resolved)
	}
}

// TestConvergeJobPlacementAndResources covers what keeps two converges out of each other's way,
// and that tuning it is not an event: a changed limit must not walk the fleet over SSH again.
func TestConvergeJobPlacementAndResources(t *testing.T) {
	f := newFixture(t)
	f.grow(t, 1)
	f.reconcile(t)

	job := f.job(t)
	pod := job.Spec.Template
	terms := pod.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(terms) != 1 {
		t.Fatalf("got %d preferred anti-affinity terms, want 1", len(terms))
	}
	selector, err := metav1.LabelSelectorAsSelector(terms[0].PodAffinityTerm.LabelSelector)
	if err != nil {
		t.Fatalf("reading the anti-affinity selector: %v", err)
	}
	if !selector.Matches(labels.Set(pod.Labels)) {
		t.Errorf("the selector %s does not match a converge pod's own labels %v", selector, pod.Labels)
	}
	if got := pod.Spec.Containers[0].Resources; got.Requests.Cpu().IsZero() || len(got.Limits) != 0 {
		t.Errorf("default resources = %+v, want requests and no limits", got)
	}

	f.setResources(t, corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("2Gi"),
	}})
	f.reconcile(t)
	if f.job(t).UID != job.UID || !f.job(t).DeletionTimestamp.IsZero() {
		t.Fatal("changing the resources replaced a running converge")
	}

	f.waitForConverge(t)
	f.reconcile(t)
	f.addWorker(t, "10.0.0.10")
	f.reconcile(t)
	next := f.job(t)
	if next.UID == job.UID {
		t.Fatal("the grown fleet started no new converge")
	}
	if got := next.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String(); got != "2Gi" {
		t.Errorf("memory limit = %s, want 2Gi", got)
	}
}

// TestConvergeJobInvalidIsReported covers resources only the Job's own validation refuses, which
// would otherwise be an error in the manager's log and nothing on the resource.
func TestConvergeJobInvalidIsReported(t *testing.T) {
	f := newFixture(t)
	f.setResources(t, corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
	})
	f.grow(t, 1)

	if _, err := f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.cp)}); err == nil {
		t.Fatal("a request above its limit was accepted")
	}
	f.refresh(t)
	if got := f.condition(t, controlplanev1.ConvergedCondition); got.Reason != "ConvergeJobInvalid" {
		t.Errorf("Converged reason = %q, want ConvergeJobInvalid", got.Reason)
	}
}

// TestReconcileResolvesThePackageWhileMachinesBoot covers each place a new cluster waits for a
// machine: a registry that refuses is reported there, holds nothing up, is not reported once it
// answers, and is not asked again after that.
func TestReconcileResolvesThePackageWhileMachinesBoot(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		address  bool
		waiting  string
	}{
		{
			name:    "waiting for an address",
			waiting: "WaitingForAddress",
		},
		{
			name:     "waiting for an address behind a fixed endpoint",
			endpoint: "10.0.0.100",
			waiting:  "InventoryIncomplete",
		},
		{
			name:    "waiting for ssh",
			address: true,
			waiting: "WaitingForSSH",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.r.Probe = stubProbe{reachable: false}
			f.cp.Spec.Distro.OCIRef = "oci://registry.test/k3s:v1.34.1"
			f.cp.Spec.ControlPlaneEndpoint.Host = tt.endpoint
			if tt.endpoint != "" {
				f.cp.Spec.ControlPlaneEndpoint.Port = 6443
			}
			if err := f.c.Update(t.Context(), f.cp); err != nil {
				t.Fatalf("naming a tag: %v", err)
			}

			calls := 0
			refuse := true
			f.r.Resolve = func(ctx context.Context, source string, opts converge.ResolveOptions) (string, string, error) {
				calls++
				if refuse {
					return "", "", errors.New("401 unauthorized")
				}
				return stubResolve(ctx, source, opts)
			}

			if tt.address {
				f.grow(t, 1)
			} else {
				f.reconcile(t)
			}
			f.reconcile(t)
			if got := f.condition(t, controlplanev1.ConvergedCondition); got.Reason != "DistroUnresolved" {
				t.Fatalf("Converged reason = %q while the registry refuses, want DistroUnresolved", got.Reason)
			}
			if got := len(f.machines(t)); got != 1 {
				t.Fatalf("got %d machines while the registry refuses, want 1", got)
			}

			refuse = false
			f.reconcile(t)
			if got := f.cp.Status.Distro.Digest; got != stubDigest {
				t.Errorf("status.distro.digest = %q, want %s", got, stubDigest)
			}
			if got := f.condition(t, controlplanev1.ConvergedCondition); got.Reason != tt.waiting {
				t.Errorf("Converged reason = %q once the registry answers, want %s", got.Reason, tt.waiting)
			}

			before := calls
			f.reconcile(t)
			if calls != before {
				t.Error("asked the registry again for a reference it had already resolved")
			}

			f.cp.Spec.Distro.Arch = "arm64"
			if err := f.c.Update(t.Context(), f.cp); err != nil {
				t.Fatalf("changing the architecture: %v", err)
			}
			f.reconcile(t)
			if calls != before+1 {
				t.Errorf("asked the registry %d times after the architecture changed, want once", calls-before)
			}
		})
	}
}
