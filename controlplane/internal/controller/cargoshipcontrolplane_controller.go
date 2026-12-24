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

// Package controller holds the control-plane provider's reconciler.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"

	"github.com/colonel-byte/cargoship/pkg/distro"
	"github.com/colonel-byte/cargoship/pkg/zarfstate"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	controlplanev1 "github.com/colonel-byte/cluster-api-provider-cargoship/controlplane/api/v1alpha1"
	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/converge"
	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/dockerconfig"
	"github.com/colonel-byte/cluster-api-provider-cargoship/pkg/sshkey"
)

// How long to wait before looking again, per situation.
//
// None of these is a deadline. Every one of them is "nothing to do yet, ask again shortly", which
// is the whole of this provider's answer to machines and API servers coming up on their own
// schedules: there is no step anywhere that gives up because something took too long.
const (
	// waitForInfrastructure is used while machines are being created and getting addresses, and
	// while a converge is in flight. Short, because these are the states an operator watches.
	waitForInfrastructure = 15 * time.Second
	// defaultDriftInterval is how often a converged fleet is re-converged to catch drift.
	defaultDriftInterval = 10 * time.Minute
	// waitForOwner is how long to wait for a reference another controller is about to write --
	// here, Cluster API setting itself as the control plane's owner.
	waitForOwner = 2 * time.Second
)

// DigestResolver pins a package reference to the digest it names now.
//
// It exists so a converge can be started without a registry to talk to. The one implementation
// outside tests is converge.ResolveDigest, which SetupWithManager installs.
type DigestResolver func(ctx context.Context, source string, opts converge.ResolveOptions) (pinned, digest string, err error)

// PackageVerifier checks a pinned package reference against a Cosign public key.
//
// It exists for the reason DigestResolver does. The one implementation outside tests is
// converge.VerifyPackage, which SetupWithManager installs.
type PackageVerifier func(ctx context.Context, source string, signatureKey []byte, opts converge.ResolveOptions) error

// verifiedPackage is one successful check. The digest stands for the package's contents, so the
// answer holds for every control plane that asks for the same three.
type verifiedPackage struct {
	digest, arch, key string
}

// ZarfStateFunc reads the registry half of a Zarf deployment's state, and the certificate
// authority for that registry where the cluster holds one.
//
// One function for both because a caller wants both or neither, and because it lets a test stand
// in for a Zarf deployment without one. The one implementation outside tests is zarfState, which
// SetupWithManager installs.
type ZarfStateFunc func(ctx context.Context, opts zarfstate.Options) (zarfstate.Registry, []byte, error)

// CargoshipControlPlaneReconciler converges a fleet to a cargoship package.
type CargoshipControlPlaneReconciler struct {
	client.Client
	// ConvergeImage is the image a converge Job runs: this binary's own, whose converge
	// subcommand is the other half of convergejob.go.
	ConvergeImage string
	// ConvergeNamespace is the namespace every converge Job, and the secrets its pod mounts,
	// live in: the manager's own, so an SSH key or registry credential never lands in a
	// namespace a tenant can read. See docs/agent/choice-converge-job.md.
	ConvergeNamespace string
	// Probe reports whether a host is accepting SSH. Replaced in tests.
	Probe Prober
	// Nodes lists the workload cluster's Nodes, for the gate on releasing a pre-terminate hook.
	// Replaced in tests.
	Nodes NodeListFunc
	// Resolve pins a package reference to the digest it names, when a converge is about to be
	// started for a reference no digest is recorded for yet. Replaced in tests.
	Resolve DigestResolver
	// Verify checks a package's signature from its metadata, before there is a pod to pull it.
	// Replaced in tests.
	Verify PackageVerifier
	// verified is every package a signature has been checked for, as verifiedPackage. In memory,
	// so a restart checks again rather than trusting a status somebody could have written.
	verified sync.Map
	// Records reads what a registry holds, for a spec.distro that names a package rather than
	// referencing one. Replaced in tests.
	Records RecordLister
	// ZarfState reads a Zarf deployment's registry credentials, for a spec.distro that asks for
	// them. Replaced in tests.
	ZarfState ZarfStateFunc
	// SecretNamespaces are the namespaces other than a control plane's own that it may name a
	// secret in. Empty refuses every cross-namespace reference; see the flag's comment in
	// pkg/manager for why that is the default.
	SecretNamespaces []string
	// RESTConfig is the connection ZarfState reads over. It is the manager's own, so the
	// credentials are the controller's service account rather than a kubeconfig it does not have.
	RESTConfig *rest.Config
}

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=cargoshipcontrolplanes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=cargoshipcontrolplanes/status;cargoshipcontrolplanes/finalizers;cargoshipcontrolplanes/scale,verbs=get;update;patch
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=cargoshipconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines;machines/status,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// The converge Job, and the service account its pod reports back through. The role grants that
// account one verb on one secret, which this manager may hand out because it holds it itself.
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=create;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=create;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch
// Every infrastructure provider's machine kind, because the infrastructure machine each Machine
// gets is cloned from whatever template the control plane names and that kind is not known here.
// The consequence, stated plainly rather than left to be worked out: this manager can write every
// object in infrastructure.cluster.x-k8s.io in the cluster, not only the ones it clones.
// KubeadmControlPlane carries the same grant for the same reason, so narrowing it would need a
// mechanism Cluster API does not have rather than a tighter marker here.
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;list;watch;create;update;patch;delete

// Reconcile walks the control plane one step towards its desired state.
//
// It never blocks on the fleet. Each pass either finds something to do and does it, or finds
// something to wait for and requeues; the one long operation -- the cargoship apply, which walks
// every host over SSH and takes minutes -- is started in a Job and observed by the passes
// that follow. See convergejob.go for why that cannot be a requeue.
func (r *CargoshipControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)

	cp := &controlplanev1.CargoshipControlPlane{}
	if err := r.Get(ctx, req.NamespacedName, cp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	cluster, err := capiutil.GetOwnerCluster(ctx, r.Client, cp.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cluster == nil {
		logger.V(1).Info("waiting for the owning Cluster to be set")
		return ctrl.Result{RequeueAfter: waitForOwner}, nil
	}

	patchHelper, err := patch.NewHelper(cp, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	defer func() {
		setReadyCondition(cp)
		if err := patchHelper.Patch(ctx, cp); err != nil && reterr == nil {
			reterr = err
		}
	}()

	cp.Status.ObservedGeneration = cp.Generation
	cp.Status.Selector = machineSelector(cluster.Name, cp.Name).String()

	if !cp.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, cluster, cp)
	}
	controllerutil.AddFinalizer(cp, controlplanev1.ControlPlaneFinalizer)

	if !ptr.Deref(cluster.Status.Initialization.InfrastructureProvisioned, false) {
		logger.V(1).Info("waiting for the cluster infrastructure")
		setCondition(cp, controlplanev1.AvailableCondition, metav1.ConditionFalse,
			"WaitingForInfrastructure", "the cluster infrastructure is not provisioned yet")
		return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil
	}

	return r.reconcileNormal(ctx, cluster, cp)
}

// reconcileNormal is the happy path, in the order the steps have to happen in.
func (r *CargoshipControlPlaneReconciler) reconcileNormal(
	ctx context.Context,
	cluster *clusterv1.Cluster,
	cp *controlplanev1.CargoshipControlPlane,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Every machine in the cluster, control plane and MachineDeployment workers alike. This is
	// the departure from KubeadmControlPlane, and the reason for it is that cargoship converges a
	// whole fleet in one run: the hosts share an /etc/hosts file and a firewall, and two
	// uncoordinated SSH walks over them would fight. See docs/agent/choice-one-converge.md.
	machines, err := r.clusterMachines(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Cluster API deletes a cluster's workers before the control plane, so this is the reconcile
	// that owns a worker's hook while the whole cluster is going -- and holding one here would
	// gate a departing worker on a converge of survivors that are themselves about to be
	// destroyed. A cluster being deleted because it is broken would never satisfy that, and
	// nothing in this provider gives up, so the Cluster would wait forever.
	if !cluster.DeletionTimestamp.IsZero() {
		logger.V(1).Info("the cluster is being deleted, releasing the pre-terminate hooks")
		if err := r.cancelConverge(ctx, cp); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.releasePreTerminateHooks(ctx, machines, everyMachine)
	}

	controlPlaneMachines := filterControlPlane(machines)

	// 1. Bring the control-plane machine count to spec.replicas, one machine per pass so each
	//    creation is observed before the next.
	if result, done, err := r.reconcileReplicas(ctx, cluster, cp, controlPlaneMachines); err != nil || !done {
		return result, err
	}

	// 2. The pre-terminate hook, on every machine we manage. It has to be in place before a
	//    deletion rather than at deletion time, because by then the machine is already being
	//    drained and there is no window left to claim.
	if err := r.ensurePreTerminateHooks(ctx, machines); err != nil {
		return ctrl.Result{}, err
	}

	// 3. Build the inventory from the machines that are reachable now. One without an address is
	//    skipped rather than waited for.
	endpoint := r.endpoint(cp, controlPlaneMachines)
	if endpoint == "" {
		logger.V(1).Info("waiting for a control-plane machine to get an address")
		setCondition(cp, controlplanev1.MachinesReadyCondition, metav1.ConditionFalse,
			"WaitingForAddress", "no control-plane machine has an address yet")
		r.resolveEarly(ctx, cp, "WaitingForAddress", "no control-plane machine has an address yet")
		return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil
	}

	inv, clusterConfigRaw, registryAuthHash, valuesFromHash, err := r.buildInventory(ctx, cluster, cp, machines, endpoint)
	if err != nil {
		if errors.Is(err, converge.ErrClusterConfig) {
			// Reported as a converge that will not happen rather than as an inventory that is
			// not ready yet, which is what the machines are: they are fine, the document is
			// wrong, and only an edit to it changes that.
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "ClusterConfigInvalid", err.Error())
			r.updateStatusCounts(cp, controlPlaneMachines, false)
			// Not an error, for the reason the refused version change below is not: it waits on
			// a person, and an error here would log a stack trace per retry.
			logger.V(1).Info("cluster config rejected", "reason", err.Error())
			return ctrl.Result{RequeueAfter: r.driftInterval(cp)}, nil
		}
		setCondition(cp, controlplanev1.MachinesReadyCondition, metav1.ConditionFalse, "InventoryIncomplete", err.Error())
		// Not an error to escalate: "no machine has an address yet" is the ordinary state of a
		// cluster being created, and returning it as an error would log a stack trace per pass.
		logger.V(1).Info("inventory not ready", "reason", err.Error())
		r.resolveEarly(ctx, cp, "InventoryIncomplete", err.Error())
		return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil
	}
	if len(inv.Skipped) > 0 {
		logger.V(1).Info("some machines have no address yet", "skipped", inv.Skipped)
	}
	setCondition(cp, controlplanev1.MachinesReadyCondition, metav1.ConditionTrue, "HostsResolved",
		fmt.Sprintf("%d of %d machines are addressable", len(inv.Hosts), len(machines)))

	// 4. Is the leader even accepting SSH? A dial with a short timeout, not a phase: cargoship's
	//    own retry would sit inside the apply for fifteen minutes waiting for a machine that is
	//    still booting, holding the fleet's one converge and telling the operator nothing.
	leader := firstController(inv)
	if ok, err := r.Probe.Reachable(ctx, leader); err != nil || !ok {
		reason := "the control-plane machine is not accepting ssh yet"
		if err != nil {
			reason = err.Error()
		}
		logger.V(1).Info("waiting for ssh", "host", leader.Address, "reason", reason)
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "WaitingForSSH", reason)
		r.resolveEarly(ctx, cp, "WaitingForSSH", reason)
		return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil
	}

	// 5. Resolve the package reference, and record it. See distroSource for what a tagged
	//    reference does and does not get you.
	//
	//    A spec.distro naming a package rather than referencing one has to read the registry to
	//    resolve it, so the credentials and the CA that step 7 otherwise stages for the converge
	//    are staged here instead. Only that form pays for it: a resync of a converged cluster
	//    then rewrites a Docker configuration file it had no reason to touch, which is the price
	//    of resolving a name at all.
	var caBundle, dockerConfig []byte
	staged := cp.Spec.Distro.Name != ""
	if staged {
		if caBundle, dockerConfig, err = r.stageRegistryAccess(ctx, cp); err != nil {
			return ctrl.Result{}, err
		}
	}

	source, err := distroSource(ctx, cp, r.Records, caBundle)
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "DistroUnresolved", err.Error())
		return ctrl.Result{}, err
	}

	signatureKey, err := r.signatureKey(ctx, cp)
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "SignatureKeyUnusable", err.Error())
		return ctrl.Result{}, err
	}

	applyRaw, err := json.Marshal(cp.Spec.Apply)
	if err != nil {
		return ctrl.Result{}, err
	}
	fingerprint, err := converge.DesiredState{
		Hosts:         inv.DesiredHosts(),
		ClusterConfig: clusterConfigRaw,
		Endpoint:      endpoint,
		DistroRef:     source,
		// Only when an operator asked for it. See AdoptRepublishedPackageAnnotation: the digest
		// is read and reported either way, and folding it in is what turns a republished package
		// into a converge nobody triggered.
		DistroDigest: adoptRepublished(cp),
		Apply:        applyRaw,
		// Empty unless spec.apply.credentialRotation is Immediate, so with the Drift default a
		// rotated secret changes nothing here and is delivered at the next drift converge.
		RegistryAuthHash: registryAuthHash,
		// Always folded in: a valuesFrom source exists to change what lands on the hosts, so a
		// rotated one must not hash identical to the converge before it.
		ValuesFromHash: valuesFromHash,
		// Folded in so that naming a key, or rotating one, is an event. Without it an operator
		// who turned verification on for a converged fleet would get silence: the fingerprint
		// would match, the apply would be skipped, and nothing would ever be verified.
		SignatureKey: signatureKey,
	}.Fingerprint()
	if err != nil {
		return ctrl.Result{}, err
	}

	// 6. A version change gets a person's attention before it gets a converge.
	//
	//    After the fingerprint rather than before it, because the fingerprint is what says
	//    whether the change could even take effect -- and after resolution, so status.distro
	//    still reports what the registry holds for an operator deciding what to do about it.
	if from, changing := versionChange(cp); changing {
		switch {
		case cp.Status.LastAppliedHash == fingerprint:
			// A version with no package behind it. The fleet runs what the package installs,
			// so this one changes nothing and no approval would make it change anything --
			// worth its own answer, because the alternative is a resource that reports itself
			// converged at a version it is not running.
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "VersionChangeInert",
				fmt.Sprintf("spec.version changed from %s to %s, but spec.distro still names the package "+
					"installing %s, so a converge would change nothing. Point spec.distro at a package "+
					"that installs %s.", from, cp.Spec.Version, from, cp.Spec.Version))
			r.updateStatusCounts(cp, controlPlaneMachines, false)
			logger.V(1).Info("version change names no new package", "from", from, "to", cp.Spec.Version)
			return ctrl.Result{RequeueAfter: r.driftInterval(cp)}, nil

		case cp.Annotations[controlplanev1.ApproveVersionChangeAnnotation] != cp.Spec.Version:
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "VersionChangeRefused",
				fmt.Sprintf("spec.version changed from %s to %s, and this provider has no rollout: "+
					"a converge would upgrade every host in place, unsupervised. "+
					"Set the annotation %s=%s to approve it.",
					from, cp.Spec.Version, controlplanev1.ApproveVersionChangeAnnotation, cp.Spec.Version))
			r.updateStatusCounts(cp, controlPlaneMachines, false)
			// Not an error: it is a decision waiting on a person, and an error here would log a
			// stack trace per retry and back off a reconcile that has nothing to retry.
			logger.V(1).Info("version change not approved", "from", from, "to", cp.Spec.Version)
			return ctrl.Result{RequeueAfter: r.driftInterval(cp)}, nil
		}
	}

	// 7. Nothing to do: the fleet matches the last successful converge, so another apply would
	//    change nothing. Requeue slowly to catch drift.
	if cp.Status.LastAppliedHash == fingerprint {
		r.updateStatusCounts(cp, controlPlaneMachines, true)
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionTrue, "UpToDate",
			"the fleet matches the desired state")
		if n := unjoined(machines); n > 0 {
			// A machine whose Node never appears usually means nothing is stamping
			// spec.providerID on the Nodes, so Cluster API cannot match them up. Re-applying
			// cannot change that -- a late machine address changes the fingerprint and lands
			// in the branch below instead -- and the Machine watch wakes this reconcile the
			// moment a node reference appears.
			setCondition(cp, controlplanev1.MachinesReadyCondition, metav1.ConditionFalse, "WaitingForNodeRef",
				fmt.Sprintf("%d of %d machines have no node reference yet; the fleet is converged, "+
					"so this usually means nothing is setting spec.providerID on the Nodes",
					n, len(machines)))
		}
		return ctrl.Result{RequeueAfter: r.driftInterval(cp)}, nil
	}

	// 8. Read what the registry needs, and start or observe the converge.
	//
	//    Both are done here rather than beside the SSH key. The pull secret writes a file, and a
	//    cluster that is already converged resyncs for all sorts of reasons and has no business
	//    rewriting it; the CA bundle is read in the reconcile rather than inside the converge so
	//    that a missing secret is an error on the resource instead of a failure minutes later.
	if !staged {
		if caBundle, dockerConfig, err = r.stageRegistryAccess(ctx, cp); err != nil {
			return ctrl.Result{}, err
		}
	}

	run, err := r.startConverge(ctx, cluster, cp, fingerprint, func(ctx context.Context) (converge.Spec, error) {
		// Here rather than in step 5 because resolving asks the registry, and a converged fleet
		// resyncing should not need its registry to be up.
		pinned, err := r.resolvePackage(ctx, cp, source, signatureKey, caBundle, dockerConfig)
		if err != nil {
			return converge.Spec{}, err
		}

		return converge.Spec{
			Fingerprint:  fingerprint,
			Inventory:    inv,
			DockerConfig: dockerConfig,
			Options: converge.Options{
				Source:                  pinned,
				Architecture:            cp.Spec.Distro.Arch,
				CABundle:                caBundle,
				SignatureKey:            signatureKey,
				InsecureSkipTLSVerify:   cp.Spec.Distro.InsecureSkipTLSVerify,
				Concurrency:             int(cp.Spec.Apply.Concurrency),
				WorkerConcurrent:        cp.Spec.Apply.WorkerConcurrent,
				ModifyHosts:             cp.Spec.Apply.ModifyHosts,
				ModifyFirewall:          cp.Spec.Apply.ModifyFirewall,
				LabelNodes:              cp.Spec.Apply.LabelNodes,
				AllowDowngrade:          cp.Spec.Apply.AllowDowngrade,
				AllowUnmanagedNodes:     hasDeletingMachines(machines),
				ControlPlaneReplicas:    int(ptr.Deref(cp.Spec.Replicas, 1)),
				ControlPlaneInitialized: ptr.Deref(cp.Status.Initialization.ControlPlaneInitialized, false),
				Timeout:                 time.Duration(cp.Spec.Apply.TimeoutSeconds) * time.Second,
			},
		}, nil
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	switch run.State {
	case converge.StateRunning:
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "Converging",
			convergingMessage(len(inv.Hosts), run))
		r.updateStatusCounts(cp, controlPlaneMachines, false)
		logger.V(1).Info("converging", "hosts", len(inv.Hosts), "phase", run.Progress.Phase,
			"index", run.Progress.Index, "total", run.Progress.Total)
		return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil

	case converge.StateFailed:
		logger.Error(run.Err, "converge failed")
		r.recordHosts(cp, inv, run)
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "ConvergeFailed", run.Err.Error())
		// Forgotten so the next pass runs again rather than reporting the same failure forever.
		// The backoff comes from the requeue, not from the Job.
		if err := r.forgetConverge(ctx, cp); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil

	case converge.StateSucceeded:
		if err := r.writeKubeConfig(ctx, cluster, cp, run.KubeConfig); err != nil {
			setCondition(cp, controlplanev1.AvailableCondition, metav1.ConditionFalse, "KubeConfigUnavailable", err.Error())
			return ctrl.Result{}, err
		}

		r.recordHosts(cp, inv, run)
		cp.Status.Version = cp.Spec.Version
		// The contract field that releases worker machines to be created. It is set once the
		// credentials exist, which is the first moment anything could have talked to the API.
		cp.Status.Initialization.ControlPlaneInitialized = ptr.To(true)
		r.updateStatusCounts(cp, controlPlaneMachines, true)
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionTrue, "Converged",
			fmt.Sprintf("converged %d hosts", len(inv.Hosts)))
		setCondition(cp, controlplanev1.AvailableCondition, metav1.ConditionTrue, "Available",
			"the control plane is answering")

		// The survivors have now been converged without the departing hosts in the inventory,
		// so their /etc/hosts and firewall rules no longer name a machine that is going. That is
		// most of the window the pre-terminate hook was held open for -- the rest is the
		// replacement having actually joined and been labelled, which the converge succeeding
		// says nothing about. See holdPreTerminateHooks.
		if hold := r.holdPreTerminateHooks(ctx, cluster, cp, machines); hold != "" {
			setCondition(cp, controlplanev1.MachinesReadyCondition, metav1.ConditionFalse,
				"WaitingForReplacementNodes", hold)
			logger.Info("holding the pre-terminate hook", "reason", hold)
			// Deliberately without recording the hash or forgetting the run: the hash would send
			// the next pass down the up-to-date branch, which releases no hooks, and the finished
			// Job answers with this same outcome rather than converging the fleet again.
			return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil
		}
		if err := r.releasePreTerminateHooks(ctx, machines, deletingOnly); err != nil {
			return ctrl.Result{}, err
		}

		cp.Status.LastAppliedHash = fingerprint
		if err := r.forgetConverge(ctx, cp); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("converged", "hosts", len(inv.Hosts), "changed", run.Changed)
		return ctrl.Result{RequeueAfter: r.driftInterval(cp)}, nil
	}

	return ctrl.Result{RequeueAfter: waitForInfrastructure}, nil
}

// convergingMessage is how far the in-flight apply has got, for the Converged condition while it
// runs.
//
// It is the only thing that changes about a converging resource for minutes at a time, so it is
// what an operator reads to tell a slow phase from a stuck one. The phase comes from cargoship's
// progress sink, which is empty until the apply enters its first phase.
func convergingMessage(hosts int, run *converge.Run) string {
	if run.Progress.Phase == "" {
		return fmt.Sprintf("converging %d hosts", hosts)
	}
	return fmt.Sprintf("converging %d hosts: phase %d of %d, %s",
		hosts, run.Progress.Index, run.Progress.Total, run.Progress.Phase)
}

// caBundleField is the key a CA bundle is conventionally kept under in a secret -- the same one
// Kubernetes uses for the cluster's own certificate in a service account's token secret.
const caBundleField = "ca.crt"

// signatureKeyField is the key a Cosign public key is kept under -- the name cosign's own
// keypair generation gives the public half, so a secret made from one needs no renaming.
const signatureKeyField = "cosign.pub"

// adoptRepublished is the discovered package's content digest when the annotation asking a
// converge to follow a republished package is set, and empty otherwise.
//
// Empty rather than absent from the fingerprint, which is the same thing: the field is
// omitempty, so an unannotated resource hashes exactly as it did before discovery existed.
func adoptRepublished(cp *controlplanev1.CargoshipControlPlane) string {
	if cp.Annotations[controlplanev1.AdoptRepublishedPackageAnnotation] != "true" {
		return ""
	}
	return cp.Status.Distro.RecordDigest
}

// resolvePackage pins source to a digest and, where spec.distro names a signature key, refuses a
// package the key does not verify.
//
// Refused here so that no pod holding the fleet's SSH key is started for it. The pod verifies
// again as it pulls, because only it reads the package's contents.
func (r *CargoshipControlPlaneReconciler) resolvePackage(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
	source string,
	signatureKey, caBundle, dockerConfig []byte,
) (string, error) {
	opts := converge.ResolveOptions{
		Architecture:          cp.Spec.Distro.Arch,
		CABundle:              caBundle,
		InsecureSkipTLSVerify: cp.Spec.Distro.InsecureSkipTLSVerify,
		DockerConfig:          dockerConfig,
	}
	pinned, err := r.resolveDigest(ctx, cp, source, opts)
	if err != nil {
		return "", err
	}
	if r.packageVerified(cp, signatureKey) {
		return pinned, nil
	}
	if err := r.Verify(ctx, pinned, signatureKey, opts); err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "PackageNotVerified", err.Error())
		return "", fmt.Errorf("unable to verify the distro package %s: %w", pinned, err)
	}
	r.verified.Store(verifiedPackage{cp.Status.Distro.Digest, cp.Spec.Distro.Arch, string(signatureKey)}, true)
	return pinned, nil
}

// packageVerified reports whether the package in status needs no check: there is no key to check
// it against, or this process already has.
func (r *CargoshipControlPlaneReconciler) packageVerified(cp *controlplanev1.CargoshipControlPlane, signatureKey []byte) bool {
	if len(signatureKey) == 0 {
		return true
	}
	_, ok := r.verified.Load(verifiedPackage{cp.Status.Distro.Digest, cp.Spec.Distro.Arch, string(signatureKey)})
	return ok
}

// resolveDigest pins source to a digest, so the pod pulls that and not whatever the tag has moved
// to, and records the digest in status.
//
// A tag is resolved once: distroSource keeps status.distro.digest for as long as the reference is
// the one it was resolved from, so a later converge -- a machine added, say -- installs the same
// package rather than quietly upgrading the fleet to a republished one. See
// docs/agent/choice-distro-pinning.md.
//
// The exception is a package an operator asked to follow when it is republished: there a converge
// exists to install the new contents, so each one resolves again.
func (r *CargoshipControlPlaneReconciler) resolveDigest(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
	source string,
	opts converge.ResolveOptions,
) (string, error) {
	if cp.Status.Distro.Digest != "" && adoptRepublished(cp) == "" {
		return converge.Pin(source, cp.Status.Distro.Digest), nil
	}
	pinned, digest, err := r.Resolve(ctx, source, opts)
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "DistroUnresolved", err.Error())
		return "", fmt.Errorf("unable to resolve the distro package %s to a digest: %w", source, err)
	}
	cp.Status.Distro.Digest = digest
	return pinned, nil
}

// resolveEarly resolves and verifies the package while the reconcile waits for a machine, so a
// wrong tag, a refused credential or a bad signature is reported while the fleet boots rather
// than after it.
//
// Only before the first converge, and only until the reference has a verified digest, so the registry is
// not asked on every pass. reason and message are what the pass is waiting for: they go on the
// Converged condition first, so a failure an earlier pass reported does not outlive its cause.
//
// It returns nothing because it must not hold anything up: the machines do not need the registry
// yet, and the pass that called it requeues and so tries again.
func (r *CargoshipControlPlaneReconciler) resolveEarly(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
	reason, message string,
) {
	if cp.Status.LastAppliedHash != "" {
		return
	}
	setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, reason, message)

	// Each step sets its own condition; the error is only logged.
	logger := log.FromContext(ctx)
	signatureKey, err := r.signatureKey(ctx, cp)
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "SignatureKeyUnusable", err.Error())
		logger.V(1).Info("signature key not ready", "reason", err.Error())
		return
	}
	if cp.Status.Distro.Digest != "" && samePackage(cp, wantedRef(cp.Spec.Distro)) && r.packageVerified(cp, signatureKey) {
		return
	}

	caBundle, dockerConfig, err := r.stageRegistryAccess(ctx, cp)
	if err != nil {
		logger.V(1).Info("registry access not ready", "reason", err.Error())
		return
	}
	source, err := distroSource(ctx, cp, r.Records, caBundle)
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "DistroUnresolved", err.Error())
		logger.V(1).Info("distro package not resolved", "reason", err.Error())
		return
	}
	if _, err := r.resolvePackage(ctx, cp, source, signatureKey, caBundle, dockerConfig); err != nil {
		logger.V(1).Info("distro package not usable", "reason", err.Error())
	}
}

// stageRegistryAccess reads the credentials and the certificates the registry needs, and returns
// both for whatever is about to talk to it: the certificates, and the credentials as a
// dockerconfigjson payload, nil where the pull is anonymous.
//
// The two are together because neither is any use without the other and both report themselves
// the same way: as a condition on the resource rather than as a failure minutes into a converge.
// It sets the condition and returns the error, so a caller only has to return it.
//
// The credentials are also merged into this process's own Docker configuration when spec.distro
// names a package rather than referencing one, because resolving the name reads the registry from
// here. A converge never reads that file: its pod is handed the payload.
func (r *CargoshipControlPlaneReconciler) stageRegistryAccess(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
) (caBundle, dockerConfig []byte, err error) {
	if cp.Spec.Distro.FromZarfState {
		caBundle, dockerConfig, err = r.stageFromZarfState(ctx, cp)
		if err != nil {
			return nil, nil, err
		}
	} else {
		if dockerConfig, err = r.pullSecret(ctx, cp); err != nil {
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "PullSecretUnusable", err.Error())
			return nil, nil, err
		}
		if caBundle, err = r.caBundle(ctx, cp); err != nil {
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "CABundleUnusable", err.Error())
			return nil, nil, err
		}
	}

	if cp.Spec.Distro.Name != "" && len(dockerConfig) > 0 {
		if err := dockerconfig.Merge(dockerConfig); err != nil {
			setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "PullSecretUnusable", err.Error())
			return nil, nil, err
		}
	}
	return caBundle, dockerConfig, nil
}

// stageFromZarfState does the same for a registry a Zarf deployment stood up, reading what it
// needs out of that deployment's own state rather than out of secrets an operator wrote.
//
// The credentials go into the same Docker configuration file a pull secret would, because that
// file is still the only place the pull reads them from. The listing that resolves the package
// reads it too -- distro.ListMirroredOptions falls back to it when handed no username -- so
// nothing has to be threaded through for either.
func (r *CargoshipControlPlaneReconciler) stageFromZarfState(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
) (caBundle, dockerConfig []byte, err error) {
	registry, caBundle, err := r.ZarfState(ctx, zarfstate.Options{RESTConfig: r.RESTConfig})
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "ZarfStateUnreadable", err.Error())
		return nil, nil, err
	}

	// Attempted rather than refused, which is the opposite of what the state's mTLS strategy
	// reads like. Zarf's registry is configured `clientauth: verify-client-cert-if-given`
	// (packages/init/.../zarf-registry/chart/templates/_helpers.tpl), so a client certificate is
	// verified where one is offered and never required: the certificate Zarf issues belongs to
	// the per-node registry proxy, which presents it on a node's behalf. A controller holding
	// only the CA connects. See docs/agent/choice-registry-credentials.md.
	if registry.UsesMTLS() {
		log.FromContext(ctx).V(1).Info("the zarf registry records an mTLS strategy; "+
			"connecting with its CA and no client certificate of our own",
			"mtlsStrategy", registry.MTLSStrategy)
	}

	// The pull-only pair, because reading records and pulling a package is all this does. Zarf
	// writes both pairs, so the fallback is for a state somebody assembled by hand rather than
	// for anything zarf produces.
	username, password := registry.PullUsername, registry.PullPassword
	if username == "" || password == "" {
		username, password = registry.PushUsername, registry.PushPassword
	}

	dockerConfig, err = dockerconfig.Credential(registryHost(cp.Spec.Distro.Registry), username, password)
	if err != nil {
		setCondition(cp, controlplanev1.ConvergedCondition, metav1.ConditionFalse, "ZarfStateUnusable", err.Error())
		return nil, nil, err
	}
	return caBundle, dockerConfig, nil
}

// zarfState reads a Zarf deployment's registry and the CA that signed its certificate.
//
// A missing CA is not a failure. The secret only exists where Zarf manages the registry's TLS, so
// a registry serving a publicly signed certificate -- an external one, usually -- has none, and
// there is nothing extra for the pull to trust.
func zarfState(ctx context.Context, opts zarfstate.Options) (zarfstate.Registry, []byte, error) {
	registry, err := zarfstate.Load(ctx, opts)
	if err != nil {
		return zarfstate.Registry{}, nil, err
	}

	caBundle, err := zarfstate.LoadCABundle(ctx, opts)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return zarfstate.Registry{}, nil, err
		}
		caBundle = nil
	}
	return registry, caBundle, nil
}

// registryHost is spec.distro.registry with any repository prefix taken off, which is how the
// Docker credential store keys an entry. See dockerconfig.MergeCredential.
func registryHost(registry string) string {
	host, _, _ := strings.Cut(strings.TrimSpace(registry), "/")
	return host
}

// caBundle returns the certificates spec.distro.caBundleSecretRef names, and nil when the field is
// unset, in which case the pull trusts the controller's own roots and nothing more.
func (r *CargoshipControlPlaneReconciler) caBundle(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
) ([]byte, error) {
	if cp.Spec.Distro.CABundleSecretRef == nil {
		return nil, nil
	}

	key, err := cp.Spec.Distro.CABundleSecretRef.Key(cp.Namespace, r.SecretNamespaces)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, key, secret); err != nil {
		return nil, fmt.Errorf("unable to read the ca bundle secret %s: %w", key, err)
	}

	bundle := secret.Data[caBundleField]
	if len(bundle) == 0 {
		return nil, fmt.Errorf("ca bundle secret %s has no %q field, or it is empty", key, caBundleField)
	}
	return bundle, nil
}

// signatureKey returns the Cosign public key spec.distro.signatureKeySecretRef names, and nil when
// the field is unset, in which case nothing is verified: cargoship warns that it had no key to
// check a signature against and pulls the package anyway, signed or not.
//
// Read in the reconcile, before the fingerprint, for the same reason the CA bundle is: a secret
// that is missing or has the wrong key in it is worth a condition on the resource now rather than
// a failed converge several minutes from now. Unlike the CA bundle it is read on every pass rather
// than only on the ones that converge, which is the point -- a trust anchor deleted under a
// converged fleet should say so at the next drift interval, not at the next change to the spec.
// It touches nothing on the way, unlike the pull secret, which writes a file.
func (r *CargoshipControlPlaneReconciler) signatureKey(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
) ([]byte, error) {
	if cp.Spec.Distro.SignatureKeySecretRef == nil {
		return nil, nil
	}

	key, err := cp.Spec.Distro.SignatureKeySecretRef.Key(cp.Namespace, r.SecretNamespaces)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, key, secret); err != nil {
		return nil, fmt.Errorf("unable to read the signature key secret %s: %w", key, err)
	}

	pub := secret.Data[signatureKeyField]
	if len(pub) == 0 {
		return nil, fmt.Errorf("signature key secret %s has no %q field, or it is empty", key, signatureKeyField)
	}
	return pub, nil
}

// pullSecret returns the registry credentials spec.distro.pullSecretRef names, as the
// dockerconfigjson payload the pull reads, and nil when the field is unset.
//
// A missing or malformed secret is returned as an error rather than ignored. Falling back to
// anonymous access would turn "the credentials are wrong" into a pull that fails deep inside
// cargoship with a 401 against a registry the operator believed they had authenticated to.
func (r *CargoshipControlPlaneReconciler) pullSecret(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
) ([]byte, error) {
	if cp.Spec.Distro.PullSecretRef == nil {
		return nil, nil
	}

	key, err := cp.Spec.Distro.PullSecretRef.Key(cp.Namespace, r.SecretNamespaces)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, key, secret); err != nil {
		return nil, fmt.Errorf("unable to read the pull secret %s: %w", key, err)
	}

	payload, ok := secret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return nil, fmt.Errorf("pull secret %s has no %q field: it must be a kubernetes.io/dockerconfigjson secret",
			key, corev1.DockerConfigJsonKey)
	}
	if err := dockerconfig.Validate(payload); err != nil {
		return nil, fmt.Errorf("unable to use the pull secret %s: %w", key, err)
	}
	return payload, nil
}

// buildInventory decodes the cluster config and builds the cargoship inventory.
//
// It returns the raw config alongside the inventory because the fingerprint hashes the bytes the
// API server stored, not the decoded struct: a struct round-trip would drop any key cargoship
// gained in a later version and quietly stop noticing changes to it.
//
// registryAuthHash is the hash of the credentials resolved from spec.registryAuthSecretRef, and
// is empty unless spec.apply.credentialRotation is Immediate: delivering new credentials drains
// and restarts every node, so a rotation only becomes a converge when the operator said it
// should. With Drift the rotation still lands, at the next drift converge, because every
// reconcile re-reads the secret.
func (r *CargoshipControlPlaneReconciler) buildInventory(
	ctx context.Context,
	cluster *clusterv1.Cluster,
	cp *controlplanev1.CargoshipControlPlane,
	machines []*clusterv1.Machine,
	endpoint string,
) (_ *converge.Inventory, raw []byte, registryAuthHash, valuesFromHash string, _ error) {
	if cp.Spec.ClusterConfig != nil {
		raw = cp.Spec.ClusterConfig.Raw
	}

	clusterConfig, err := converge.DecodeClusterConfig(raw)
	if err != nil {
		return nil, nil, "", "", err
	}

	// Values are resolved from the referents into the decoded config the same way registry
	// credentials are below: never into the resource, so raw -- which the fingerprint
	// hashes -- stays exactly what the API server stored, and only the merged values' hash joins
	// the fingerprint.
	valuesSources, err := r.resolveValuesFrom(ctx, cp)
	if err != nil {
		return nil, nil, "", "", err
	}
	valuesFromHash, err = converge.ApplyValuesFrom(&clusterConfig, valuesSources)
	if err != nil {
		return nil, nil, "", "", err
	}
	// Registry credentials are resolved from the secret into the decoded config, never into the
	// resource: raw -- which the fingerprint hashes -- stays exactly what the API server stored.
	if cp.Spec.RegistryAuthSecretRef != nil {
		key, err := cp.Spec.RegistryAuthSecretRef.Key(cp.Namespace, r.SecretNamespaces)
		if err != nil {
			return nil, nil, "", "", err
		}
		authSecret := &corev1.Secret{}
		if err := r.Get(ctx, key, authSecret); err != nil {
			return nil, nil, "", "", fmt.Errorf("unable to read the registry auth secret %s: %w", key, err)
		}
		payload, ok := authSecret.Data[corev1.DockerConfigJsonKey]
		if !ok {
			return nil, nil, "", "", fmt.Errorf("registry auth secret %s has no %q field: it must be a kubernetes.io/dockerconfigjson secret",
				key, corev1.DockerConfigJsonKey)
		}
		hash, err := converge.ApplyRegistryAuth(&clusterConfig, payload)
		if err != nil {
			return nil, nil, "", "", fmt.Errorf("registry auth secret %s: %w", key, err)
		}
		if cp.Spec.Apply.CredentialRotation == controlplanev1.CredentialRotationImmediate {
			registryAuthHash = hash
		}
	}

	secret := &corev1.Secret{}
	key, err := cp.Spec.SSH.PrivateKeySecretRef.Key(cp.Namespace, r.SecretNamespaces)
	if err != nil {
		return nil, nil, "", "", err
	}
	if err := r.Get(ctx, key, secret); err != nil {
		return nil, nil, "", "", fmt.Errorf("unable to read the ssh key secret %s: %w", key, err)
	}
	privateKey, err := sshkey.PrivateKey(secret)
	if err != nil {
		return nil, nil, "", "", err
	}

	inv, err := converge.BuildInventory(converge.Input{
		ClusterName:   cluster.Name,
		Endpoint:      endpoint,
		ClusterConfig: clusterConfig,
		SSH: converge.SSHParams{
			User:       cp.Spec.SSH.User,
			Port:       int(cp.Spec.SSH.Port),
			PrivateKey: privateKey,
		},
		Machines: machines,
	})
	if err != nil {
		return nil, nil, "", "", err
	}
	return inv, raw, registryAuthHash, valuesFromHash, nil
}

// resolveValuesFrom reads each spec.valuesFrom referent into the form ApplyValuesFrom merges.
//
// Referents live in the control plane's own namespace, the way a Flux HelmRelease scopes its
// valuesFrom -- there is no cross-namespace form, so --secret-namespaces plays no part here. An
// optional referent that does not exist is skipped; one that exists without the key is an error,
// because that is a wiring mistake rather than an absence.
func (r *CargoshipControlPlaneReconciler) resolveValuesFrom(
	ctx context.Context,
	cp *controlplanev1.CargoshipControlPlane,
) ([]converge.ValuesSource, error) {
	var out []converge.ValuesSource
	for _, ref := range cp.Spec.ValuesFrom {
		key := client.ObjectKey{Namespace: cp.Namespace, Name: ref.Name}
		valuesKey := ref.ValuesKey
		if valuesKey == "" {
			valuesKey = "values.yaml"
		}
		name := fmt.Sprintf("valuesFrom %s %s key %q", strings.ToLower(ref.Kind), key, valuesKey)

		var payload []byte
		var found bool
		switch ref.Kind {
		case "Secret":
			secret := &corev1.Secret{}
			if err := r.Get(ctx, key, secret); err != nil {
				if ref.Optional && apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("unable to read %s: %w", name, err)
			}
			payload, found = secret.Data[valuesKey]
		default: // ConfigMap; the schema admits nothing else.
			cm := &corev1.ConfigMap{}
			if err := r.Get(ctx, key, cm); err != nil {
				if ref.Optional && apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("unable to read %s: %w", name, err)
			}
			var s string
			if s, found = cm.Data[valuesKey]; found {
				payload = []byte(s)
			} else {
				payload, found = cm.BinaryData[valuesKey]
			}
		}
		if !found {
			return nil, fmt.Errorf("%s is missing", name)
		}
		out = append(out, converge.ValuesSource{
			Name:       name,
			Payload:    payload,
			TargetPath: ref.TargetPath,
		})
	}
	return out, nil
}

// endpoint is the host clients reach the API through.
//
// A cluster that will ever hold more than one controller should set spec.controlPlaneEndpoint to
// something that survives a machine being replaced. Falling back to the first machine's address is
// right for a single-controller cluster and a trap for any other, so it is logged when it happens.
func (r *CargoshipControlPlaneReconciler) endpoint(
	cp *controlplanev1.CargoshipControlPlane,
	controlPlaneMachines []*clusterv1.Machine,
) string {
	if cp.Spec.ControlPlaneEndpoint.Host != "" {
		return cp.Spec.ControlPlaneEndpoint.Host
	}
	for _, m := range controlPlaneMachines {
		for _, t := range []clusterv1.MachineAddressType{clusterv1.MachineInternalIP, clusterv1.MachineExternalIP} {
			for _, a := range m.Status.Addresses {
				if a.Type == t && a.Address != "" {
					return a.Address
				}
			}
		}
	}
	return ""
}

// driftInterval is how long to wait before re-converging a fleet that already matches.
func (r *CargoshipControlPlaneReconciler) driftInterval(cp *controlplanev1.CargoshipControlPlane) time.Duration {
	if cp.Spec.Apply.DriftIntervalSeconds > 0 {
		return time.Duration(cp.Spec.Apply.DriftIntervalSeconds) * time.Second
	}
	return defaultDriftInterval
}

// recordHosts writes the per-host outcome of a converge onto the status.
func (r *CargoshipControlPlaneReconciler) recordHosts(
	cp *controlplanev1.CargoshipControlPlane,
	inv *converge.Inventory,
	run *converge.Run,
) {
	byAddress := map[string]converge.Host{}
	for _, h := range inv.Hosts {
		byAddress[h.Address] = h
	}

	out := make([]controlplanev1.HostStatus, 0, len(inv.Hosts))
	for _, summary := range run.Hosts {
		status := controlplanev1.HostStatus{
			Address: summary.Host,
			Changed: summary.Changed,
			// Reported as a pair: the count of phases that named this host is unreadable
			// without the count that reported per-host at all.
			PhasesNamed:     int32(summary.Named),     //nolint:gosec // a phase count cannot overflow
			PhasesReporting: int32(summary.Reporting), //nolint:gosec // a phase count cannot overflow
		}
		if h, ok := byAddress[summary.Host]; ok {
			status.Machine = h.Machine.Name
			status.Role = h.Role
		}
		out = append(out, status)
	}
	cp.Status.Hosts = out
}

// updateStatusCounts fills in the contract's replica counts.
func (r *CargoshipControlPlaneReconciler) updateStatusCounts(
	cp *controlplanev1.CargoshipControlPlane,
	controlPlaneMachines []*clusterv1.Machine,
	upToDate bool,
) {
	var ready, available int32
	for _, m := range controlPlaneMachines {
		if m.Status.NodeRef.Name != "" {
			ready++
		}
		if isAvailable(m) {
			available++
		}
	}

	cp.Status.Replicas = ptr.To(int32(len(controlPlaneMachines))) //nolint:gosec // a replica count cannot overflow
	cp.Status.ReadyReplicas = ptr.To(ready)
	cp.Status.AvailableReplicas = ptr.To(available)

	// Up to date is a property of the fleet's state rather than of a machine, because this
	// provider converges hosts in place instead of replacing them: a machine is as current as
	// the last converge that included it. So the caller passes whether the last successful
	// converge matches what is wanted now -- the fingerprint comparison it has already made --
	// and every machine is up to date or none is.
	//
	// It used to be the replica count unconditionally, which read as "everything is current"
	// while a version change sat unapproved or a converge was still running.
	if upToDate {
		cp.Status.UpToDateReplicas = cp.Status.Replicas
	} else {
		cp.Status.UpToDateReplicas = ptr.To(int32(0))
	}
}

// versionChange reports the version the last successful converge installed, when spec.version has
// moved away from it.
//
// status.version rather than the machines' own versions, because a machine's spec.version is
// fixed when it is created and this provider never replaces a machine -- so after an in-place
// upgrade the machines would disagree with the fleet forever, and a gate reading them would
// refuse every converge from then on. status.version is written only by a successful converge,
// so it is what the hosts last had installed.
func versionChange(cp *controlplanev1.CargoshipControlPlane) (string, bool) {
	from := cp.Status.Version
	// Empty is a control plane that has never converged, where there is nothing to have changed.
	if from == "" || from == cp.Spec.Version {
		return "", false
	}
	return from, true
}

// writeKubeConfig publishes the admin credentials as the secret Cluster API expects.
func (r *CargoshipControlPlaneReconciler) writeKubeConfig(
	ctx context.Context,
	cluster *clusterv1.Cluster,
	cp *controlplanev1.CargoshipControlPlane,
	kubeconfig []byte,
) error {
	if len(kubeconfig) == 0 {
		return fmt.Errorf("the converge returned no admin credentials")
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			// The name is fixed by convention, not chosen: everything from clusterctl to Rancher
			// Turtles looks for <cluster>-kubeconfig.
			Name:      fmt.Sprintf("%s-kubeconfig", cluster.Name),
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: cluster.Name,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: controlplanev1.GroupVersion.String(),
					Kind:       "CargoshipControlPlane",
					Name:       cp.Name,
					UID:        cp.UID,
					Controller: ptr.To(true),
				},
			},
		},
		Data: map[string][]byte{kubeConfigSecretKey: kubeconfig},
		Type: clusterv1.ClusterSecretType,
	}

	if err := r.Create(ctx, secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("unable to create the kubeconfig secret: %w", err)
		}
		// Updated rather than left alone: the credentials are read fresh from the control plane
		// on each converge, and an endpoint that changed makes the stored copy wrong.
		if err := r.Update(ctx, secret); err != nil {
			return fmt.Errorf("unable to update the kubeconfig secret: %w", err)
		}
	}
	return nil
}

// SetupWithManager wires the reconciler up.
func (r *CargoshipControlPlaneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Probe == nil {
		r.Probe = &DialProbe{}
	}
	if r.Nodes == nil {
		r.Nodes = r.workloadNodes
	}
	if r.Resolve == nil {
		r.Resolve = converge.ResolveDigest
	}
	if r.Verify == nil {
		r.Verify = converge.VerifyPackage
	}
	if r.Records == nil {
		r.Records = distro.ListMirrored
	}
	if r.ZarfState == nil {
		r.ZarfState = zarfState
	}
	if r.RESTConfig == nil {
		r.RESTConfig = mgr.GetConfig()
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&controlplanev1.CargoshipControlPlane{}).
		Owns(&clusterv1.Machine{}).
		// Not Owns: the Job is in the manager's namespace, where an owner reference cannot reach.
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(controlPlaneForConverge)).
		// Worker machines are not owned by this control plane but are part of its converge, so
		// nothing else would wake it when one appears, gets an address, or is deleted. This watch
		// is what makes a MachineDeployment scale-up join the fleet without waiting for the drift
		// interval.
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.controlPlanesForMachine),
		).
		// A rotated registry auth secret is only an event for a control plane that opted into
		// Immediate credential rotation; everything else picks it up at the drift interval.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.controlPlanesForRegistryAuthSecret),
		).
		Named("cargoshipcontrolplane").
		Complete(r)
}

// controlPlanesForRegistryAuthSecret maps a Secret to the control planes that both reference it
// as their registryAuthSecretRef and asked for Immediate credential rotation.
//
// The Drift ones are filtered out here rather than in the reconcile, because with Drift the
// fingerprint does not see the credentials and the reconcile would be a guaranteed no-op: every
// secret write in the management cluster would wake every control plane for nothing.
func (r *CargoshipControlPlaneReconciler) controlPlanesForRegistryAuthSecret(ctx context.Context, obj client.Object) []ctrl.Request {
	list := &controlplanev1.CargoshipControlPlaneList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}

	var out []ctrl.Request
	for i := range list.Items {
		cp := &list.Items[i]
		if cp.Spec.RegistryAuthSecretRef == nil ||
			cp.Spec.Apply.CredentialRotation != controlplanev1.CredentialRotationImmediate {
			continue
		}
		// A reference whose namespace is not allowed maps to nothing: the reconcile could not
		// have read that secret, so its rotation cannot be its event.
		key, err := cp.Spec.RegistryAuthSecretRef.Key(cp.Namespace, r.SecretNamespaces)
		if err != nil {
			continue
		}
		if key.Namespace != obj.GetNamespace() || key.Name != obj.GetName() {
			continue
		}
		out = append(out, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)})
	}
	return out
}
