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
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1 "github.com/colonel-byte/cluster-api-provider-cargoship/controlplane/api/v1alpha1"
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
