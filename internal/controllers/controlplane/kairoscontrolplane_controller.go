/*
Copyright 2024 The Kairos CAPI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or
implied. See the License for the specific language governing
permissions and limitations under the License.
*/

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bootstrapv1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/bootstrap/v1beta2"
	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
	"github.com/kairos-io/cluster-api-provider-kairos/internal/infrastructure"
)

// KairosControlPlaneReconciler reconciles a KairosControlPlane object
type KairosControlPlaneReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// APIReader reads straight from the API server, bypassing the cache. The
	// template-ownership step reads a ClusterClass through it, so that only
	// get permission is needed and a missing permission fails the reconcile
	// instead of leaving it waiting on an informer that never syncs. nil falls
	// back to Client (unit tests).
	APIReader client.Reader

	// WorkloadClientFactory builds a client for the workload cluster from its
	// `<cluster>-kubeconfig` Secret. It backs the etcd-leave handshake (ADR 0005
	// §E.3), which must reach the workload apiserver. nil → defaultWorkloadClient;
	// tests inject a fake. Kept as a struct field (not a hard dependency on
	// remote.NewClusterClient) so unit tests need no live workload cluster.
	WorkloadClientFactory func(ctx context.Context, cluster *clusterv1.Cluster) (client.Client, error)

	// MemberClientFactory builds a client for the kube-apiserver of one
	// control-plane member, addressed by an IP from its Machine's
	// status.addresses. The etcd-leave handshake uses it so that, while any
	// staying member answers, its traffic does not go through the
	// control-plane endpoint (ADR 0014). nil → defaultMemberClient; tests
	// inject a fake.
	MemberClientFactory func(ctx context.Context, cluster *clusterv1.Cluster, ip string) (client.Client, error)

	// identityMu guards identityCheckedAt, the in-memory rate limit of the
	// periodic workload-identity recheck (ADR 0015 PR-2, ha_identity.go).
	identityMu        sync.Mutex
	identityCheckedAt map[string]time.Time

	// memberAddressMu guards memberAddressCheckedAt, the in-memory rate limit
	// of the probe that fills a missing member-address record (KD-98 PR-2,
	// ha_leave_member_record.go). A probe that fails writes nothing, so
	// without a limit it would repeat on every pass.
	memberAddressMu        sync.Mutex
	memberAddressCheckedAt map[string]time.Time

	// orphanMu guards orphanCheckedAt, the in-memory rate limit of the orphan
	// etcd-member check (ADR 0015 PR-3, ha_etcd_orphans.go).
	orphanMu        sync.Mutex
	orphanCheckedAt map[string]time.Time
}

const controlPlaneLBServiceSuffix = "control-plane-lb"

// kcpUnsupportedDistributionKubeadm is the distribution name a KairosControlPlane
// cannot run in P1. ADR 0010 ships kubeadm as a bootstrap (worker-join)
// distribution only; a kubeadm control plane is deferred to P2, so the KCP enum
// stays [k0s, k3s]. Kept as a literal here (not the bootstrap api constant) to
// decouple this refusal from the bootstrap enum flip that admits kubeadm on the
// webhook-less KairosConfigTemplate.
const kcpUnsupportedDistributionKubeadm = "kubeadm"

// joinerGateRequeueAfter is the backstop requeue interval while waiting for the
// HA init machine to become joinable (NodeRef + KubeconfigReady + etcd health)
// before creating the next join machine (ADR 0005 Phase 3, OQ-A), and while a
// k0s joiner is pending: the k0s join-token extension (ADR 0013) runs on these
// requeues. The Machine and Secret watches normally wake the reconcile on the
// relevant transitions; this is the safety net.
const joinerGateRequeueAfter = 15 * time.Second

// The HA join-token Secret name/labels/data-key are defined once in the
// bootstrap API package (bootstrapv1beta2) so this controller (which creates +
// owns the Secret) and the bootstrap controller (which resolves + pushes into
// it) agree on one name/label. Local aliases keep the call sites terse and the
// KCP Secret-watch predicate can match by the type label (KD-15) rather than by
// name suffix, keeping it distinct from the kubeconfig Secret.
const (
	controlPlaneJoinTokenSecretTypeLabel = bootstrapv1beta2.ControlPlaneJoinTokenSecretTypeLabel
	controlPlaneJoinTokenSecretTypeValue = bootstrapv1beta2.ControlPlaneJoinTokenSecretTypeValue
)

// kubeconfigReadyTimeout is a package-local alias for the canonical
// constant in the API package. The API package owns it (single source of
// truth) because the validating webhook needs the same value to enforce
// SSHFallback.ActivateAfter > KubeconfigReadyTimeout, and the SSH fallback
// sibling reconciler uses it as the activation baseline. See
// api/controlplane/v1beta2/timeouts.go for the value and rationale.
// The SSHFallback opt-in is the recovery surface for operators whose
// workload VMs have no network path back to the management apiserver.
const kubeconfigReadyTimeout = controlplanev1beta2.KubeconfigReadyTimeout

//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kairoscontrolplanes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kairoscontrolplanes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kairoscontrolplanes/finalizers,verbs=update
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;machines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters/status;machines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusterclasses,verbs=get
//+kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=kairosconfigs;kairosconfigtemplates,verbs=get;list;watch;create;update;patch;delete
// Infrastructure-provider access (KD-6: enumerated, no resource wildcard).
// We clone an infra Machine from its *MachineTemplate (get on the templates),
// create the resulting infra Machine, and re-get it on AlreadyExists; getNodeIP
// reads the infra Machine (and the CAPV VSphereVM fallback) for a best-effort
// node IP. We never update/patch infra Machines (the controller owner-ref is
// set on the in-memory object before Create) and never delete them directly
// (they cascade via the CAPI Machine's OwnerReferences — KD-11), and never
// list/watch them (the control-plane manager registers no infra-kind watch; the
// bootstrap controller owns the infra Watches via its own list/watch grant).
// metal3machines/-templates added for CAPM3 (ADR 0004). kairosfleetmachines/-templates
// added for the Kairos fleet provider (ADR 0008): the control-plane provider clones
// the KairosFleetMachineTemplate and creates the per-Machine KairosFleetMachine, same
// create;get access as the other infra kinds. Metal3Cluster, KairosFleetCluster, and
// BareMetalHost are deliberately absent: we never read them (CAPI core copies the
// endpoint per KD-12; CAPM3 mediates BMH; the fleet provider owns its own Cluster).
// Infrastructure resources are granted by GROUP, not by an enumerated list of
// resource names. A control-plane provider has to clone a machine template and
// read the machine for whichever infrastructure provider the user picked, and
// that set is open-ended: enumerating it meant every new provider was denied at
// the API server until this line was edited, with the failure surfacing only as
// an opaque "is forbidden" on the KairosControlPlane. Cluster API's own core
// controller grants the infrastructure group the same way and for the same
// reason. Verbs stay minimal — this is a wildcard over resources, not verbs.
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;list;watch;create;update;patch;delete
// customresourcedefinitions (contract-versioned ref resolution, ADR 0006) and
// events both live in internal/controllers/shared — both managers need them.
// services;endpoints: the control-plane manager owns the LB Service and reads
// its Endpoints to discover the control-plane endpoint.
//+kubebuilder:rbac:groups="",resources=services;endpoints,verbs=get;list;watch;create;update;patch
// virtualmachineinstances: on CAPK the controller fills that LB Service's
// Endpoints, and resolves a node's IP, from each control-plane VMI
// (getKubevirtVMIIP in infra_lookup.go). Unstructured reads bypass the
// manager's cache, so get is enough. The bootstrap controller declares the same
// rule for its own reads, and the flat install merges the two roles, so the gap
// only showed under clusterctl: each provider there gets only its own
// package's markers, and without this one every VMI read was forbidden and the
// CAPK API load balancer never got a backend.
//+kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get
// Secrets: the KCP controller reads the workload kubeconfig Secret (KD-3b node
// push) and rewrites its server URL, and creates/owns the HA join-token Secret
// (ADR 0005 Phase 3) and the CAPK kubeconfig rewrite. It previously relied on
// verbs borrowed from the sibling bootstrap controller's grant; declared here
// explicitly. (KD-46 minimization: no delete — the join-token/kubeconfig Secrets
// cascade via owner references, not direct deletes.)
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch

// Reconcile is part of the main kubernetes reconciliation loop
//
// Scope-limit: this PR (KD-14) introduces a deferred patch.Helper.Patch that
// ONLY fires on the early-exit paths (no-Cluster, delete). The hot path
// continues to issue r.Status().Update directly because it relies on
// Update-not-Patch semantics for zero-valued status fields (see the
// "Status().Update() vs Patch()" comment further down). Unifying the hot path
// behind the patch helper is tracked as KD-37 and lands on
// refactor/kcp-patch-helper-unify post-alpha-2.
//
// Named returns (result, retErr) are required so the deferred Patch closure
// can combine its error into retErr via errors.Join.
func (r *KairosControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := ctrl.LoggerFrom(ctx)

	// Fetch the KairosControlPlane instance
	kcp := &controlplanev1beta2.KairosControlPlane{}
	if err := r.Get(ctx, req.NamespacedName, kcp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Initialize patch helper BEFORE any early returns so paths that don't run
	// the hot-path r.Status().Update still flush observedGeneration and
	// condition transitions. (KD-14.)
	patchHelper, err := patch.NewHelper(kcp, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Always set observedGeneration so even early-return paths reconcile it.
	kcp.Status.ObservedGeneration = kcp.Generation

	// patchOnExit controls whether the deferred Patch fires. It defaults to
	// false because the hot path issues its own r.Status().Update and a
	// follow-up Patch with a stale resourceVersion would conflict. Every
	// early-exit path that wants the observedGeneration/condition changes
	// persisted MUST set patchOnExit = true immediately before returning.
	// reconcileDelete signals via skipPatch=true when it has already issued
	// a bare r.Update for the terminal finalizer-remove step; in that case
	// the deferred Patch must be bypassed to avoid racing with the
	// apiserver removing the object after the last finalizer drops.
	patchOnExit := false
	defer func() {
		if !patchOnExit {
			return
		}
		if perr := patchHelper.Patch(ctx, kcp); perr != nil {
			retErr = errors.Join(retErr, perr)
		}
	}()

	// Handle deletion. reconcileDelete signals via skipPatch=true when it
	// has already finalized the object via a bare r.Update; otherwise the
	// deferred Patch should flush observedGeneration/conditions on the
	// non-terminal drain-requeue path.
	if !kcp.DeletionTimestamp.IsZero() {
		// A paused Cluster holds deletion too, as it does for upstream
		// KubeadmControlPlane. Deleting the control plane marks every
		// control-plane Machine for deletion and strips their etcd-leave hooks,
		// neither of which can be undone, so an operator who paused the cluster
		// (maintenance, a manual migration) must not have that happen under
		// them. The finalizer stays, and deletion resumes on unpause.
		paused, err := r.deletionPaused(ctx, kcp)
		if err != nil {
			return ctrl.Result{}, err
		}
		if paused {
			log.Info("Deletion is paused for this KairosControlPlane")
			patchOnExit = true
			return ctrl.Result{}, nil
		}
		res, skipPatch, derr := r.reconcileDelete(ctx, log, kcp)
		if !skipPatch {
			patchOnExit = true
		}
		return res, derr
	}

	// Add finalizer if needed. Kept as a bare r.Update so this spec write is
	// flushed independently of the deferred Patch (which only runs on early
	// exits). After the bare Update we re-anchor the patch helper against
	// the post-Update in-memory state, then re-apply the observedGeneration
	// mutation so the deferred Patch on early-exit paths still produces a
	// diff. Cleanup is part of KD-37.
	if !controllerutil.ContainsFinalizer(kcp, controlplanev1beta2.KairosControlPlaneFinalizer) {
		controllerutil.AddFinalizer(kcp, controlplanev1beta2.KairosControlPlaneFinalizer)
		// Snapshot the desired status before the bare Update wipes our local
		// observedGeneration mutation from the patch-helper diff base.
		desiredObservedGeneration := kcp.Status.ObservedGeneration
		if err := r.Update(ctx, kcp); err != nil {
			return ctrl.Result{}, err
		}
		// r.Update rewrote kcp from the server response, clobbering our
		// in-memory Status.ObservedGeneration. Re-create the patch helper
		// against the fresh state, then re-set the field so the deferred
		// Patch still flushes it on early-exit paths.
		patchHelper, err = patch.NewHelper(kcp, r.Client)
		if err != nil {
			return ctrl.Result{}, err
		}
		kcp.Status.ObservedGeneration = desiredObservedGeneration
	}

	// Find the owning Cluster
	cluster, err := util.GetClusterFromMetadata(ctx, r.Client, kcp.ObjectMeta)
	if err != nil {
		// If the error is due to missing cluster-name label or Cluster not found,
		// try to find the Cluster by searching for Clusters that reference this KairosControlPlane
		errMsg := err.Error()
		if errMsg == "no \"cluster.x-k8s.io/cluster-name\" label present" ||
			apierrors.IsNotFound(err) ||
			(errMsg != "" && (errMsg == "failed to get Cluster/kairos-cluster: Cluster.cluster.x-k8s.io \"kairos-cluster\" not found" ||
				errMsg == "Cluster.cluster.x-k8s.io \"kairos-cluster\" not found")) {
			log.Info("cluster-name label missing or Cluster not found via metadata, searching for Cluster that references this control plane", "error", errMsg)
			cluster, err = r.findClusterForControlPlane(ctx, log, kcp)
			if err != nil {
				log.Error(err, "Failed to find cluster for control plane")
				return ctrl.Result{}, err
			}
			if cluster != nil {
				// Set the label on the KairosControlPlane
				if kcp.Labels == nil {
					kcp.Labels = make(map[string]string)
				}
				kcp.Labels[clusterv1.ClusterNameLabel] = cluster.Name
				if err := r.Update(ctx, kcp); err != nil {
					log.Error(err, "Failed to update KairosControlPlane with cluster-name label")
					return ctrl.Result{}, err
				}
				log.Info("Set cluster-name label on KairosControlPlane", "cluster", cluster.Name)
				// Return to trigger a new reconcile with the label set.
				// The r.Update above already persisted the spec change AND
				// bumped resourceVersion; do NOT fire the deferred patch.
				return ctrl.Result{Requeue: true}, nil
			}
		} else {
			log.Error(err, "Failed to get cluster from metadata")
			return ctrl.Result{}, err
		}
	}
	if cluster == nil {
		log.Info("Cluster is not available yet")
		// Flush observedGeneration via the deferred Patch.
		patchOnExit = true
		return ctrl.Result{}, nil
	}

	// Respect Cluster.spec.paused and the cluster.x-k8s.io/paused annotation.
	// This is the CAPI provider contract, and it is load-bearing for
	// `clusterctl move`: move pauses the Cluster, copies every object to the
	// target management cluster, then deletes the originals here. A control
	// plane that keeps reconciling through that window creates and deletes
	// Machines against a cluster that is being moved out from under it.
	//
	// It matters outside move too — spec.paused is how an operator stops
	// reconciliation for any maintenance, and this controller creates and
	// deletes infrastructure.
	//
	// observedGeneration was already set above; the deferred Patch flushes it
	// with any condition transitions a previous Reconcile left in flight.
	// FailureReason/FailureMessage are deliberately not cleared: latched
	// failure state still reflects the last real observation and clears on the
	// first successful Reconcile after resume.
	//
	// CABPK uses paused.EnsurePausedCondition here, which also surfaces a
	// Paused condition. That helper needs v1beta2 metav1.Conditions and these
	// types still carry v1beta1 clusterv1.Conditions, so adopt it with the
	// conditions migration (KD-13) rather than before it.
	if annotations.IsPaused(cluster, kcp) {
		log.Info("Reconciliation is paused for this KairosControlPlane")
		patchOnExit = true
		return ctrl.Result{}, nil
	}

	// Make the referenced templates owned by the Cluster, or by its
	// ClusterClass for a template the Clusters of a class share, so
	// `clusterctl move` carries them; without it a moved control plane lands
	// on the target naming templates that stayed behind. Done before any
	// machine work so a template is owned from the first reconcile, not only
	// once a clone happens.
	if err := r.reconcileTemplateOwnerRefs(ctx, kcp, cluster); err != nil {
		return ctrl.Result{}, err
	}

	// ADR 0016: the control plane's distribution follows its Machines. Read
	// what the KCP-owned Machines run from their KairosConfigs, write an empty
	// spec.distribution (from the Machines when they agree, from the
	// KairosConfigTemplate when there are none), and decide whether membership
	// changes are held: kubeadm in spec or the template, or Machines that are
	// mixed, unknown or disagree with spec. This replaces the old resolve-and-
	// persist step and both kubeadm refusals. It runs BEFORE any machine
	// creation or etcd-leave logic, so every later distributionOf(kcp) sees
	// the written value. The hold itself is applied in reconcileMachines and
	// the conditions in markDistributionConditions below.
	guard, err := r.reconcileDistribution(ctx, log, kcp, cluster)
	if err != nil {
		if apierrors.IsConflict(err) {
			// Another writer changed the KCP after this reconcile read it, and
			// the optimistic lock kept their edit. Their change re-enqueues the
			// KCP; this is the backstop.
			log.Info("The KairosControlPlane changed while spec.distribution was being written; retrying")
			return ctrl.Result{RequeueAfter: distributionWriteConflictRequeueAfter}, nil
		}
		return ctrl.Result{}, err
	}
	if guard.wroteSpec {
		// Re-anchor the status patch helper against the post-Patch state so
		// the deferred Patch on early-exit paths still produces a clean diff.
		patchHelper, err = patch.NewHelper(kcp, r.Client)
		if err != nil {
			return ctrl.Result{}, err
		}
		kcp.Status.ObservedGeneration = kcp.Generation
	}

	// Reconcile control plane machines. machinesResult carries a requeue when
	// the HA joiner-sequencing gate is holding back the next join machine
	// (ADR 0005 Phase 3) — it is applied at the end of Reconcile so status is
	// still refreshed while we wait for the init machine to become joinable.
	machinesResult, err := r.reconcileMachines(ctx, log, kcp, cluster, guard)
	if err != nil {
		// Use "%s" as format string and pass error as argument to satisfy linter
		conditions.MarkFalse(kcp, clusterv1.ReadyCondition, controlplanev1beta2.ControlPlaneInitializationFailedReason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.MarkFalse(kcp, controlplanev1beta2.AvailableCondition, controlplanev1beta2.ControlPlaneInitializationFailedReason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		kcp.Status.FailureReason = controlplanev1beta2.ControlPlaneInitializationFailedReason
		kcp.Status.FailureMessage = err.Error()
		// Use Status().Update() to ensure all status fields are included
		if updateErr := r.Status().Update(ctx, kcp); updateErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update KCP status: %w", updateErr)
		}
		return ctrl.Result{}, nil
	}

	// reconcileMachines returned nil -- clear any latched failure status
	// unconditionally. Maintainer-confirmed decision #3: gating on
	// ReadyReplicas > 0 conflated "API server not ready yet" with "failure
	// observed", forcing operators to manually clear failureReason/Message
	// to unblock orchestration. API readiness is a v1beta2 condition
	// concern, not a failure-fields concern. (KD-14.)
	kcp.Status.FailureReason = ""
	kcp.Status.FailureMessage = ""

	// Track previous initialized state to detect transitions
	wasInitialized := kcp.Status.Initialized

	// Ensure the control-plane LoadBalancer Service exists for KubeVirt clusters.
	// This runs BEFORE reconcileKubeconfig so resolveExpectedServer can read the
	// LB endpoint the sanitizer forces into the CAPK kubeconfig's server URL.
	if isKubevirtControlPlane(kcp) {
		if err := r.reconcileControlPlaneLB(ctx, log, kcp, cluster); err != nil {
			log.Error(err, "Failed to reconcile control plane load balancer service")
		}
	}

	// ADR 0011: the management side no longer trusts a node-written
	// kubeconfig verbatim. reconcileKubeconfig owns the contract Secret
	// `<cluster>-kubeconfig` and KubeconfigReadyCondition: it validates the
	// contract against the internal/kubeconfig sanitizer (must be a fixed
	// point), adopts/rebuilds a clean legacy Secret through S5, forces the
	// server the controller knows, pins the CA on a KCP annotation nodes cannot
	// write, and neutralizes unsafe/oversized/unparseable/CA-mismatched content
	// empty-in-place (never delete). It runs BEFORE updateStatus so the
	// initialized check below sees S5 output, and it never returns a hard error
	// for a rejected/absent kubeconfig (that is a condition, not a wedge).
	//
	// The Secret watch (SetupWithManager) wakes us when a node writes the
	// contract or staging Secret, so no requeue is needed on the missing case.
	kubeconfigReady, err := r.reconcileKubeconfig(ctx, log, kcp, cluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile kubeconfig: %w", err)
	}
	if !kubeconfigReady {
		log.V(4).Info("Contract kubeconfig not yet usable; waiting for node push or recovery (ADR 0011)",
			"cluster", cluster.Name)
	}

	// Update status (reads the now-sanitized contract Secret for the initialized
	// check).
	if err := r.updateStatus(ctx, log, kcp, cluster); err != nil {
		return ctrl.Result{}, err
	}

	// Update Cluster status
	if err := r.updateClusterStatus(ctx, log, kcp, cluster); err != nil {
		log.Error(err, "Failed to update cluster status")
		// Don't fail the reconcile, just log the error
	}

	// Update conditions based on status.
	//
	// Per CAPI v1beta2 contract + KD-12: when the infrastructure provider
	// has not yet populated Cluster.Spec.ControlPlaneEndpoint, the KCP
	// MUST report that wait state distinctly from "waiting for machines"
	// so operators can tell whether they need to fix the InfraCluster's
	// endpoint or just wait for VM provisioning. The endpoint check runs
	// FIRST on the False branches because an empty endpoint is the
	// operator-actionable wait; "waiting for machines" implies the
	// endpoint is already populated and the controller is just waiting
	// on bootstrap.
	endpointReady := cluster.Spec.ControlPlaneEndpoint.IsValid()

	if kcp.Status.Initialized {
		conditions.MarkTrue(kcp, clusterv1.ReadyCondition)
		conditions.MarkTrue(kcp, controlplanev1beta2.AvailableCondition)
		if kcp.Status.ReadyReplicas > 0 {
			conditions.MarkTrue(kcp, clusterv1.ReadyCondition)
		} else {
			conditions.MarkFalse(kcp, clusterv1.ReadyCondition, controlplanev1beta2.WaitingForMachinesReadyReason, clusterv1.ConditionSeverityInfo, "Waiting for control plane machines to be ready")
		}
	} else if !endpointReady {
		const endpointMsg = "Waiting for the infrastructure provider to populate Cluster.Spec.ControlPlaneEndpoint. " +
			"Set VSphereCluster.spec.controlPlaneEndpoint (CAPV), " +
			"KubevirtCluster.spec.controlPlaneServiceTemplate (CAPK), " +
			"KairosFleetCluster.spec.controlPlaneEndpoint (Kairos fleet), " +
			"or Cluster.spec.controlPlaneEndpoint (CAPD / direct) per the provider's contract."
		conditions.MarkFalse(kcp, clusterv1.ReadyCondition, controlplanev1beta2.WaitingForInfrastructureControlPlaneEndpointReason, clusterv1.ConditionSeverityInfo, "%s", endpointMsg)
		conditions.MarkFalse(kcp, controlplanev1beta2.AvailableCondition, controlplanev1beta2.WaitingForInfrastructureControlPlaneEndpointReason, clusterv1.ConditionSeverityInfo, "%s", endpointMsg)
	} else {
		conditions.MarkFalse(kcp, clusterv1.ReadyCondition, controlplanev1beta2.WaitingForMachinesReason, clusterv1.ConditionSeverityInfo, "Waiting for control plane initialization")
		conditions.MarkFalse(kcp, controlplanev1beta2.AvailableCondition, controlplanev1beta2.WaitingForMachinesReason, clusterv1.ConditionSeverityInfo, "Waiting for control plane initialization")
	}

	// HA conditions (ADR 0005 Phase 3 + §E.4): join progress, the VIP/endpoint
	// warning, and etcd health.
	r.setHAConditions(ctx, kcp, cluster, endpointReady)

	// ADR 0016 D5: while membership changes are held because of the
	// distribution, Ready is False, and so is MachinesUpToDate (with Machines)
	// or Available plus the failure fields (without). Runs after the status
	// math above and before the identity freeze, so a freeze wins Ready. The
	// matching events are emitted once this status is persisted, below.
	markDistributionConditions(kcp, guard)

	// ADR 0015 PR-2: while the workload identity is frozen, Ready, Available
	// and EtcdHealthy are False whatever the nodes report. Runs last so no condition
	// above can report the control plane healthy while the KCP may be looking at
	// a different cluster.
	markWorkloadIdentityConditions(kcp)

	// Failure fields were cleared above immediately after reconcileMachines
	// returned nil (KD-14, maintainer-confirmed decision #3). The previous
	// `if ReadyReplicas > 0` gate at this location is intentionally removed.

	// Use Status().Update() instead of Patch() to ensure all status fields are included
	// This is important because Patch() with omitempty tags may omit zero values,
	// causing fields like ReadyReplicas to appear as null instead of 0
	// Status().Update() sends the complete status object, ensuring all fields are present
	if err := r.Status().Update(ctx, kcp); err != nil {
		if apierrors.IsConflict(err) {
			// Conflict means the object was modified, requeue to retry
			log.V(4).Info("Conflict updating KCP status, will requeue", "error", err)
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to update KCP status: %w", err)
	}

	// ADR 0016 D5: announce entering or leaving the hold only now that the
	// Ready reason the next reconcile de-duplicates against is persisted. A
	// reconcile that read a stale cached KCP sees the old Ready reason, but
	// its status update conflicts first, so it emits nothing.
	r.recordDistributionEvents(log, kcp, guard)

	log.Info("Successfully updated KCP status",
		"initialized", kcp.Status.Initialized,
		"readyReplicas", kcp.Status.ReadyReplicas,
		"replicas", kcp.Status.Replicas,
		"updatedReplicas", kcp.Status.UpdatedReplicas,
		"unavailableReplicas", kcp.Status.UnavailableReplicas,
		"observedGeneration", kcp.Status.ObservedGeneration)

	// Trigger Cluster reconciliation when status.Initialized transitions from false to true
	// This ensures the Cluster controller promptly sets ControlPlaneInitialized condition
	// We do this AFTER persisting the KCP status to ensure the Cluster controller sees the updated status
	if !wasInitialized && kcp.Status.Initialized {
		log.Info("Control plane initialized state changed, triggering Cluster reconciliation", "cluster", cluster.Name)
		if err := r.triggerClusterReconciliation(ctx, log, cluster); err != nil {
			log.V(4).Info("Failed to trigger Cluster reconciliation", "error", err)
			// Don't fail the reconcile, just log - Cluster controller will eventually reconcile
		}
	}

	// machinesResult carries the joiner-sequencing-gate requeue (if any). All
	// other paths above leave it zero-valued, so this is a no-op outside the HA
	// gate case.
	return machinesResult, nil
}

// findClusterForControlPlane searches for a Cluster that references this KairosControlPlane
func (r *KairosControlPlaneReconciler) findClusterForControlPlane(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane) (*clusterv1.Cluster, error) {
	// List all Clusters in the same namespace
	clusters := &clusterv1.ClusterList{}
	if err := r.List(ctx, clusters, client.InNamespace(kcp.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list clusters: %w", err)
	}

	// Find the Cluster that references this KairosControlPlane.
	//
	// In v1beta2 the ControlPlaneRef is a ContractVersionedObjectReference: it
	// carries only APIGroup/Kind/Name (no namespace — refs are same-namespace,
	// and the List above is already scoped to kcp.Namespace; no version — the
	// contract resolves it). Match on group+kind+name.
	expectedGroup := controlplanev1beta2.GroupVersion.Group
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		ref := cluster.Spec.ControlPlaneRef
		if !ref.IsDefined() ||
			ref.Kind != "KairosControlPlane" ||
			ref.Name != kcp.Name {
			continue
		}
		// An empty APIGroup is tolerated (older manifests that relied on the
		// kind match); otherwise it must be our control-plane group.
		if ref.APIGroup != "" && ref.APIGroup != expectedGroup {
			log.Info("Cluster ControlPlaneRef APIGroup doesn't match", "cluster", cluster.Name, "refAPIGroup", ref.APIGroup, "expectedGroup", expectedGroup)
			continue
		}
		log.Info("Found Cluster with matching ControlPlaneRef", "cluster", cluster.Name, "kind", ref.Kind)
		return cluster, nil
	}

	return nil, nil
}

// reconcileMachines runs every control-plane Machine action. guard is what
// reconcileDistribution decided this reconcile (ADR 0016), and carries the
// KCP-owned control-plane Machines it read, which this works on. While it is
// held, metadata, the identity gate and the etcd-leave sweep still run, and
// every membership change after them waits.
func (r *KairosControlPlaneReconciler) reconcileMachines(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, guard distributionGuard) (result ctrl.Result, retErr error) {
	// While a k0s joiner is pending, come back at least every
	// k0sJoinTokenRecheckInterval so its join token is extended before it lapses
	// (ADR 0013). Without this, a pending last joiner (machines == replicas)
	// leaves nothing to requeue the KCP: the gate requeue only runs while a
	// machine is still to be created, and the KCP has no resync.
	var k0sJoinerPending bool
	defer func() {
		if retErr != nil || !k0sJoinerPending || result.Requeue {
			return
		}
		if result.RequeueAfter == 0 || result.RequeueAfter > k0sJoinTokenRecheckInterval {
			result.RequeueAfter = k0sJoinTokenRecheckInterval
		}
	}()

	// Get desired replica count
	desiredReplicas := int32(1)
	if kcp.Spec.Replicas != nil {
		desiredReplicas = *kcp.Spec.Replicas
	}

	// The control-plane Machines reconcileDistribution listed this reconcile.
	machines := guard.machines

	// ADR 0018 D3.9 and D3.10: a hold, a freeze or a leave in progress returns
	// before the in-place path below, but the failure, deadline and release of
	// an in-place update must still run. They start and finish nothing.
	inPlaceReached := false
	defer func() {
		if inPlaceReached {
			return
		}
		if err := r.releaseHeldInPlace(ctx, log, kcp, machines); err != nil && retErr == nil {
			retErr = err
		}
	}()

	// Sort machines by creation timestamp (oldest first) for stable operations.
	// Names carry no order (ADR 0015 PR-4).
	sortMachinesOldestFirst(machines)

	currentReplicas := int32(len(machines))

	log.Info("Reconciling control plane machines", "desired", desiredReplicas, "current", currentReplicas)

	// ADR 0015 PR-3: say at once, not at the next scale-up, when the
	// referenced KairosConfigTemplate's hostname cannot be used for
	// control-plane nodes. createControlPlaneMachine refuses such a template.
	r.reportControlPlaneTemplateHostname(ctx, log, kcp)

	// Carry the current machineTemplate.nodeDrainTimeout onto the Machines that
	// already exist. This runs before the etcd-leave sweep below so a Machine
	// that is terminating right now picks up an edited deadline.
	if err := r.reconcileNodeDrainTimeout(ctx, log, kcp, machines); err != nil {
		return ctrl.Result{}, err
	}

	// Carry the current machineTemplate.metadata onto the Machines that already
	// exist, so an edited label reaches a running cluster without a rollout.
	// The merge is additive, and Machines being deleted are skipped, so it
	// never touches the hook of a Machine the sweep below is leaving. On the
	// other Machines it removes the etcd leave's bookkeeping, which only that
	// sweep writes (KD-92).
	if err := r.reconcileMachineMetadata(ctx, log, kcp, cluster, machines); err != nil {
		return ctrl.Result{}, err
	}

	// KD-91: record the node name on Machines created before the record
	// existed, so their etcd leave no longer depends on the KairosConfig. A
	// metadata write, not a membership change, so it runs while frozen or held
	// too. Never on a Machine being deleted, never fails the reconcile.
	r.reconcileRenderedNodeNames(ctx, log, machines)

	// ADR 0015 PR-2: before any membership action, make sure the KCP is acting
	// on the workload cluster it pinned. This pins the kube-system UID on first
	// contact (and on the first reconcile after an upgrade), rechecks it at most
	// once a minute, and holds every membership action below (etcd-leave hook
	// removal, the join-token lifetime, joiner admission, create and delete)
	// while the identity is frozen, or while a pin is due but could not be
	// taken. Like the preflight checks of the upstream kubeadm control plane, a
	// hold returns a requeue, not an error, so status is still refreshed.
	// Whole-cluster teardown never reaches this (reconcileDelete).
	identity, err := r.reconcileWorkloadIdentity(ctx, log, kcp, cluster, machines, desiredReplicas)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile the workload cluster identity: %w", err)
	}
	if identity.frozen {
		log.Info("Control-plane membership changes are frozen: the workload cluster identity changed", "detail", identity.hold)
		return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
	}
	if identity.hold != "" {
		log.Info("Holding control-plane membership changes until the workload cluster identity is pinned", "reason", identity.hold)
		return ctrl.Result{RequeueAfter: joinerGateRequeueAfter}, nil
	}

	// KD-98 PR-2: record the member address of any control-plane Machine whose
	// infrastructure provider published none, so the etcd-leave sweep below has
	// a member to dial instead of falling back to the control-plane endpoint,
	// which is the leaving member's own apiserver whenever it holds the VIP.
	//
	// After the identity reconcile, because the record is only written from an
	// address that proved it serves the pinned cluster, and before the leave
	// sweep, so a record taken this pass is available to it. Never fatal: a
	// Machine with no record keeps today's behaviour.
	r.reconcileMemberAddresses(ctx, log, kcp, cluster, machines)

	// HA (ADR 0005 §E.3): before any scale/rollout math, progress the etcd-leave
	// pre-terminate handshake for every owned control-plane Machine that is
	// terminating and still carries our hook. This single sweep covers the
	// controller's own quorum-approved deletes below, operator/MHC-initiated
	// Machine deletes, and crash recovery — the hook keeps CAPI paused (after
	// drain, node still up) until the member has cleanly left etcd, and the
	// leave starts only once CAPI has reached that pause. A workload
	// client/read error keeps the hook set (fail-safe: the delete stays blocked
	// and quorum is preserved) and requeues; an in-progress leave requeues so we
	// do not churn other machines while a member is draining out of etcd.
	for _, m := range machines {
		if m.DeletionTimestamp.IsZero() || !hasEtcdLeaveHook(m) {
			continue
		}
		done, err := r.reconcileMemberLeave(ctx, log, kcp, cluster, machines, m)
		if errors.Is(err, errWorkloadIdentityChanged) {
			log.Info("Holding the etcd leave: the workload cluster identity changed", "machine", m.Name, "reason", err.Error())
			return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to reconcile etcd member leave for %s: %w", m.Name, err)
		}
		if !done {
			return ctrl.Result{RequeueAfter: joinerGateRequeueAfter}, nil
		}
	}

	// ADR 0016 D3: while spec.distribution disagrees with what the Machines
	// run, or kubeadm is involved, hold every membership change below: the
	// join-token Secret and the k0s token, orphan etcd-member removal, and
	// every create and delete. The sweep above has already progressed the
	// leave of any Machine an operator deleted; that leave decides from the
	// Machine's own KairosConfig (D4). Like the identity hold, this returns a
	// requeue, not an error, so status is still refreshed. There is no
	// KairosConfigTemplate watch, so the requeue is what notices a template fix.
	if guard.held() {
		log.Info("Holding control-plane membership changes: the distribution does not match the control-plane Machines",
			"reason", guard.reason, "spec", guard.spec, "template", guard.template, "observed", guard.observed.String())
		return ctrl.Result{RequeueAfter: distributionHoldRequeueAfter}, nil
	}

	// HA: ensure the per-cluster join-token Secret exists before any joiner is
	// created (ADR 0005 Phase 3). For k3s the controller generates the shared
	// server token up front; for k0s the Secret is created empty and the KCP
	// mints the controller-join token into it when it admits a joiner (ADR
	// 0013). Single-node clusters skip this.
	if desiredReplicas > 1 {
		if err := r.ensureJoinTokenSecret(ctx, log, kcp, cluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to ensure join-token secret: %w", err)
		}
		// HA: ensure the per-cluster etcd-status Secret exists (Cluster-owned,
		// empty) so every control-plane node can PATCH its own member health over
		// the node-push channel (ADR 0005 §E.1). Consumed by the joiner gate,
		// EtcdHealthyCondition, and the quorum-safe-replacement guard.
		if err := r.ensureEtcdStatusSecret(ctx, log, cluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to ensure etcd-status secret: %w", err)
		}
		// ADR 0013: keep the k0s join token of every pending joiner alive, and say
		// why a joiner is stuck when the KCP cannot help it. Best effort: it never
		// fails the reconcile and never gates the scale or rollout logic below.
		if distributionOf(kcp) == "k0s" && conditions.IsTrue(kcp, controlplanev1beta2.KubeconfigReadyCondition) {
			k0sJoinerPending = r.reconcileK0sJoinTokenLifetime(ctx, log, kcp, cluster, machines)
		}
		// The join-token lifetime checks the identity on its own client; a
		// mismatch found there freezes the control plane here too.
		if _, frozen := workloadIdentityFrozen(kcp); frozen {
			return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
		}
	}

	// ADR 0015 PR-3: remove, one at a time and only when quorum allows, k0s
	// etcd members that no control-plane Machine accounts for, as upstream's
	// kubeadm control plane does in reconcileEtcdMembers. A removal in
	// progress holds every scale and rollout step below, so membership never
	// changes twice at once. It runs whatever the replica count: a removal
	// recorded before a scale to one replica is still followed to its end and
	// still holds; new removals start only on k0s HA.
	res, hold, err := r.reconcileOrphanEtcdMembers(ctx, log, kcp, cluster, machines, desiredReplicas)
	if errors.Is(err, errWorkloadIdentityChanged) {
		log.Info("Holding orphan etcd member cleanup: the workload cluster identity changed", "reason", err.Error())
		return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile orphan etcd members: %w", err)
	}
	if hold {
		return res, nil
	}

	maxSurge := int32(1)
	if kcp.Spec.RolloutStrategy != nil && kcp.Spec.RolloutStrategy.RollingUpdate != nil && kcp.Spec.RolloutStrategy.RollingUpdate.MaxSurge != nil {
		maxSurge = *kcp.Spec.RolloutStrategy.RollingUpdate.MaxSurge
	}

	plan := rolloutPlan{desiredReplicas: desiredReplicas, maxSurge: maxSurge}
	inPlaceReached = true
	// With the InPlace strategy a machine is also outdated when the template names
	// another OS image than its infrastructure machine runs.
	inPlace := inPlaceStrategy(kcp)
	var desiredImage map[string]interface{}
	if inPlace {
		if desiredImage, err = r.desiredOSImage(ctx, kcp); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		// The strategy was switched away from InPlace, possibly mid-update: no
		// replacement starts while a machine is still rebooting (ADR 0018 D3.8).
		unsettled, err := r.settleInPlaceMarks(ctx, log, machines)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(unsettled) > 0 {
			conditions.MarkFalse(kcp, controlplanev1beta2.MachinesUpToDateCondition,
				controlplanev1beta2.InPlaceUpdatingReason, clusterv1.ConditionSeverityInfo,
				"waiting for the in-place update of %s to settle before rolling out", strings.Join(unsettled, ", "))
			return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
		}
	}
	for _, machine := range machines {
		upToDate := r.machineMatchesVersion(machine, kcp.Spec.Version)
		// A machine being deleted is never updated in place, and its
		// infrastructure machine may already be gone. A machine an update was
		// started on stays in flight until that update finishes (ADR 0018 D3.1).
		if inPlace && machine.DeletionTimestamp.IsZero() {
			outdated, err := r.outdatedInPlace(ctx, kcp, machine, desiredImage)
			if err != nil {
				return ctrl.Result{}, err
			}
			upToDate = !outdated && !inPlaceInFlight(machine)
		}
		if upToDate {
			plan.updated++
			if machine.Status.NodeRef.IsDefined() {
				plan.updatedJoined++
			}
			continue
		}
		plan.outdated = append(plan.outdated, machine)
	}

	// While any machine is outdated the rollout owns every create and delete, and
	// it always returns: the scale paths below do not wait for a replacement to
	// join, so falling through to them would remove a member early.
	if len(plan.outdated) > 0 {
		if inPlace {
			return r.reconcileInPlaceRollout(ctx, log, kcp, cluster, machines, plan, desiredImage)
		}
		return r.reconcileRollout(ctx, log, kcp, cluster, guard, machines, plan)
	}
	conditions.MarkTrue(kcp, controlplanev1beta2.MachinesUpToDateCondition)

	// Create machines if needed
	if currentReplicas < desiredReplicas {
		role := r.controlPlaneRoleForNewMachine(desiredReplicas, machines)

		// HA joiner-sequencing gate (ADR 0005 Phase 3, OQ-A): a join machine is
		// not created until the init machine is joinable — NodeRef set,
		// KubeconfigReady, etcd healthy, every earlier joiner joined — and, on
		// k0s, the KCP holds a controller-join token for it (ADR 0013). Creating a
		// joiner before the init endpoint exists would fail the join.
		var joinTokenID string
		if role == bootstrapv1beta2.ControlPlaneRoleJoin {
			admission, err := r.admitJoiner(ctx, log, kcp, cluster, machines)
			if errors.Is(err, errWorkloadIdentityChanged) {
				log.Info("Holding back join machine: the workload cluster identity changed", "reason", err.Error())
				return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
			}
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to evaluate init machine joinability: %w", err)
			}
			if !admission.admitted {
				log.Info("Holding back join machine until init machine is joinable", "reason", admission.reason)
				return ctrl.Result{RequeueAfter: joinerGateRequeueAfter}, nil
			}
			joinTokenID = admission.k0sJoinTokenID
		}

		if _, err := r.createControlPlaneMachine(ctx, log, kcp, cluster, guard, role, joinTokenID); err != nil {
			if errors.Is(err, errWorkloadIdentityChanged) {
				return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
			}
			if errors.Is(err, errDistributionHeld) {
				log.Info("Holding back control-plane machine creation", "reason", err.Error())
				return ctrl.Result{RequeueAfter: distributionHoldRequeueAfter}, nil
			}
			return ctrl.Result{}, fmt.Errorf("failed to create control plane machine: %w", err)
		}
		// Only create one per reconcile to avoid over-scaling
		return ctrl.Result{}, nil
	}

	// Delete machines if needed (scale down)
	if currentReplicas > desiredReplicas {
		target := r.selectMachineForDeletion(machines, plan.outdated)
		if target != nil {
			// ADR 0005 §E.2: refuse a quorum-breaking scale-down. The guard fails
			// closed and is bypassed only under whole-cluster teardown.
			if ok, reason, err := r.canRemoveMember(ctx, kcp, cluster, target); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to evaluate etcd quorum safety: %w", err)
			} else if !ok {
				log.Info("Holding back control-plane scale-down — etcd quorum would break", "machine", target.Name, "reason", reason)
				return ctrl.Result{RequeueAfter: joinerGateRequeueAfter}, nil
			}
			// ADR 0015 PR-2: never delete a member on the word of a cluster the
			// KCP did not pin.
			if res, proceed := r.identityPreflight(ctx, log, kcp, cluster, "control-plane scale-down"); !proceed {
				return res, nil
			}
			// k3s embedded etcd has no supported member-remove (KD-5d); warn that
			// the member will linger. For k0s the sweep above drives a clean
			// `k0s etcd leave` while CAPI is paused at the pre-terminate hook.
			r.warnIfK3sEtcdLimitation(ctx, kcp, target)
			log.Info("Scaling down control plane machine", "machine", target.Name)
			if err := r.deleteControlPlaneMachine(ctx, kcp, guard, target); err != nil {
				if errors.Is(err, errWorkloadIdentityChanged) {
					return ctrl.Result{RequeueAfter: workloadIdentityFrozenRequeueAfter}, nil
				}
				if errors.Is(err, errDistributionHeld) {
					log.Info("Holding back control-plane scale-down", "machine", target.Name, "reason", err.Error())
					return ctrl.Result{RequeueAfter: distributionHoldRequeueAfter}, nil
				}
				return ctrl.Result{}, fmt.Errorf("failed to delete control plane machine: %w", err)
			}
		}
	}

	return ctrl.Result{}, nil
}

// controlPlaneRoleForNewMachine decides the ControlPlaneRole for the next
// control-plane machine to be created (ADR 0005 Phase 3, scope §1):
//   - replicas == 1 → single (no etcd cluster).
//   - replicas > 1 and no machine exists yet → init (the oldest CP machine).
//   - replicas > 1 and at least one machine exists → join.
//
// The decision resolves against the EXISTING machine set, never against
// machine names, so neither a deleted first machine nor a cluster that mixes
// index names with random names (ADR 0015 PR-4) can yield two init nodes.
func (r *KairosControlPlaneReconciler) controlPlaneRoleForNewMachine(desiredReplicas int32, existing []*clusterv1.Machine) bootstrapv1beta2.ControlPlaneRole {
	if desiredReplicas <= 1 {
		return bootstrapv1beta2.ControlPlaneRoleSingle
	}
	if len(existing) == 0 {
		return bootstrapv1beta2.ControlPlaneRoleInit
	}
	return bootstrapv1beta2.ControlPlaneRoleJoin
}

// joinAdmission is the outcome of admitJoiner.
type joinAdmission struct {
	// admitted is true when the next join machine may be created now.
	admitted bool
	// reason says why not, for the hold-back log line.
	reason string
	// k0sJoinTokenID is the ID of the k0s controller-join token the new join
	// KairosConfig must be stamped with. Empty for k3s.
	k0sJoinTokenID string
}

// admitJoiner decides whether the next join machine may be created. It runs the
// read-only join gate (initMachineJoinable) and, once that opens on k0s, makes
// sure the KCP holds a controller-join token for the joiner (ADR 0013). The
// token step replaced the gate's old "the init node pushed a token" clause.
//
// Admission also requires the pinned workload identity (ADR 0015 PR-2): on k0s
// the token mint checks it on the client it mints through; on k3s, which mints
// nothing, it is checked through the endpoint here. A mismatch returns an
// errWorkloadIdentityChanged error; a failed check holds the joiner.
func (r *KairosControlPlaneReconciler) admitJoiner(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine) (joinAdmission, error) {
	joinable, reason, err := r.initMachineJoinable(ctx, kcp, cluster, machines)
	if err != nil || !joinable {
		return joinAdmission{reason: reason}, err
	}
	if distributionOf(kcp) != "k0s" {
		if err := r.verifyIdentityViaEndpoint(ctx, log, kcp, cluster); err != nil {
			if errors.Is(err, errWorkloadIdentityChanged) {
				return joinAdmission{}, err
			}
			return joinAdmission{reason: err.Error()}, nil
		}
		return joinAdmission{admitted: true}, nil
	}
	id, reason, err := r.ensureK0sControllerJoinToken(ctx, log, kcp, cluster, machines)
	if err != nil {
		return joinAdmission{}, err
	}
	if id == "" {
		return joinAdmission{reason: reason}, nil
	}
	return joinAdmission{admitted: true, k0sJoinTokenID: id}, nil
}

// initMachineJoinable reports whether it is safe to create another join
// machine. It reads state and writes nothing. The gate is (ADR 0005 Phase 3,
// OQ-A):
//   - the init machine has Status.NodeRef set (it registered as a Node), AND
//   - KubeconfigReadyCondition is True on the KCP (the node pushed its
//     kubeconfig — KD-3b), AND
//   - the init node has reported a healthy voting etcd member into the
//     etcd-status Secret (ADR 0005 §E.1) — strict for k0s (authoritative
//     `k0s etcd member-list`), advisory for k3s (block only on an explicit
//     unhealthy report; a missing report never regresses k3s bring-up), AND
//   - every joiner created so far has finished joining, by the same per-node
//     test. This is what makes scale-up one-at-a-time; without it the init-node
//     clauses above stay true while a joiner is still booting and a second
//     joiner is cut loose, so two concurrent `etcd member add`s break quorum
//     before either member serves. See the loop below for the full failure mode.
//
// On k0s, admitJoiner then makes sure a controller-join token exists for the
// joiner. That used to be a clause here ("the init node pushed its token");
// the KCP now mints the token itself (ADR 0013).
//
// reason is a short human-readable explanation when not joinable (for
// logging/conditions).
func (r *KairosControlPlaneReconciler) initMachineJoinable(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine) (bool, string, error) {
	if len(machines) == 0 {
		return false, "init machine not created yet", nil
	}
	init := machines[0] // oldest-first sorted by caller
	if !init.Status.NodeRef.IsDefined() {
		return false, "init machine has no NodeRef yet", nil
	}
	if !conditions.IsTrue(kcp, controlplanev1beta2.KubeconfigReadyCondition) {
		return false, "kubeconfig not yet observed (KubeconfigReady not True)", nil
	}

	distribution := kcp.Spec.Distribution
	if distribution == "" {
		distribution = "k0s"
	}

	// ADR 0005 §E.1: gate joiners on the init node having reported a healthy,
	// voting etcd member into the etcd-status Secret (node-push; no etcd dial).
	// This prevents cutting a joiner loose to `--server` into an init whose etcd
	// is not yet a stable quorum member.
	etcdStatus, err := r.readEtcdStatus(ctx, cluster)
	if err != nil {
		return false, "", err
	}
	initMember, reported := etcdStatus[init.Status.NodeRef.Name]
	if distribution == "k0s" {
		// k0s is authoritative (`k0s etcd member-list`): require a healthy voting
		// report before opening the gate.
		if !reported || !initMember.Healthy || !initMember.Voting {
			return false, "init node has not yet reported a healthy voting etcd member", nil
		}
	} else {
		// k3s is health-only best-effort (KD-5d): only block if the init HAS
		// reported and explicitly says unhealthy. A missing report falls through
		// so k3s bring-up is never regressed by the reporter's best-effort nature.
		if reported && (!initMember.Healthy || !initMember.Voting) {
			return false, "init node reported an unhealthy etcd member", nil
		}
	}

	// Sequence joiners one at a time (ADR 0005 §E.1, quorum safety).
	//
	// The init-node checks above cannot see a joiner that has already been
	// created but whose etcd has not started yet: while that joiner is still
	// booting, the init remains a perfectly healthy single-member cluster and
	// reports healthy+voting, so the gate would open again and a second joiner
	// would be created. Each joiner runs `etcd member add` on boot, and two adds
	// against a one-member cluster raise the configured voter count to three
	// while one member is serving. Quorum ((N/2)+1 = 2) is then unmet, etcd stops
	// serving, the apiserver fails, and the k0s join API — which needs the
	// apiserver to validate the join token — hangs. Neither joiner can complete
	// and the cluster does not recover.
	//
	// Upstream KubeadmControlPlane sequences members for exactly this reason.
	// Blocking here is fail-safe: a joiner that never comes up stalls scale-up
	// (visible via this reason string) rather than destroying the cluster.
	for _, m := range machines[1:] {
		if !m.DeletionTimestamp.IsZero() {
			continue
		}
		if !m.Status.NodeRef.IsDefined() {
			return false, fmt.Sprintf("joiner %s has not registered a Node yet", m.Name), nil
		}
		member, memberReported := etcdStatus[m.Status.NodeRef.Name]
		if distribution == "k0s" {
			if !memberReported || !member.Healthy || !member.Voting {
				return false, fmt.Sprintf("joiner %s has not yet reported a healthy voting etcd member", m.Name), nil
			}
		} else if memberReported && (!member.Healthy || !member.Voting) {
			// k3s: same best-effort treatment as the init node above — a missing
			// report never blocks, an explicit unhealthy one does.
			return false, fmt.Sprintf("joiner %s reported an unhealthy etcd member", m.Name), nil
		}
	}
	return true, "", nil
}

// createControlPlaneMachine creates the KairosConfig, infrastructure Machine and
// Machine for one control-plane member, all three under one fresh random name
// that no Machine has had before (ADR 0015 PR-4). joinTokenID is the k0s
// controller-join token ID admitJoiner returned for a k0s join, stamped on the
// KairosConfig so the bootstrap controller renders exactly that token (ADR
// 0013); it is empty for every other role and for k3s.
//
// A failed create leaves nothing behind: the objects the attempt made are
// deleted before the error is returned, so the next reconcile starts over with
// a new name and a new KairosConfig stamped with the then-current token ID.
// When a generated name is already taken, a new one is tried.
//
// After the Machine is created it waits for the cache to show it, so the next
// reconcile cannot miss it and create one more, and then its KairosConfig, so
// the next reconcile reads what the Machine runs (ADR 0016). If either wait
// fails, the Machine is returned with the error, and nothing is deleted.
//
// It refuses while the workload identity is frozen (ADR 0015 PR-2): every
// control-plane create goes through here, so the freeze holds even for a
// caller that did not check it. The check runs before the first object of the
// first attempt, so a frozen create makes nothing that needs cleaning up. The
// same holds for the referenced KairosConfigTemplate's hostname (ADR 0015
// PR-3): a template control-plane nodes cannot use is refused up front.
//
// guard is reconcileDistribution's decision (ADR 0016). The Machine is built
// with guard.effective, never a value read again here, and the create is
// refused, before anything exists, while membership changes are held, when
// the KairosConfigTemplate is kubeadm, or when no distribution was decided.
// The kubeadm check is repeated on the template read for the merge, in case
// the template changed since the guard read it.
func (r *KairosControlPlaneReconciler) createControlPlaneMachine(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, guard distributionGuard, role bootstrapv1beta2.ControlPlaneRole, joinTokenID string) (*clusterv1.Machine, error) {
	if err := errIfIdentityFrozen(kcp, "create a control-plane Machine"); err != nil {
		return nil, err
	}
	if err := guard.errIfCannotCreate(); err != nil {
		return nil, err
	}
	// ADR 0015 PR-3: never stamp a control-plane config from a template whose
	// hostname control-plane nodes cannot use; fail before anything exists.
	if problem, err := r.controlPlaneTemplateHostnameProblem(ctx, kcp); err != nil {
		return nil, err
	} else if problem != "" {
		return nil, errors.New(problem)
	}
	for attempt := 1; ; attempt++ {
		name := newControlPlaneMachineName(kcp.Name)
		machine, err := r.createControlPlaneMachineNamed(ctx, log, kcp, cluster, guard.effective, name, role, joinTokenID)
		if err == nil {
			log.Info("Created control plane machine", "machine", name, "role", role)
			if err := waitForMachineInCache(ctx, r.Client, machine); err != nil {
				return machine, err
			}
			return machine, waitForKairosConfigInCache(ctx, r.Client, machine)
		}
		if !errors.Is(err, errControlPlaneNameTaken) || attempt >= controlPlaneMachineNameAttempts {
			return nil, err
		}
		log.Info("Control-plane machine name already taken; trying a new one", "name", name, "attempt", attempt, "error", err.Error())
	}
}

// createControlPlaneMachineNamed is one attempt of createControlPlaneMachine
// under machineName, building the Machine with distribution. It returns an
// error wrapping errControlPlaneNameTaken when an object of that name already
// exists; it never adopts one.
func (r *KairosControlPlaneReconciler) createControlPlaneMachineNamed(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, distribution, machineName string, role bootstrapv1beta2.ControlPlaneRole, joinTokenID string) (*clusterv1.Machine, error) {
	// Create KairosConfig
	kairosConfig := &bootstrapv1beta2.KairosConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: kcp.Namespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         cluster.Name,
				clusterv1.MachineControlPlaneLabel: "",
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(kcp, controlplanev1beta2.GroupVersion.WithKind("KairosControlPlane")),
			},
		},
		Spec: bootstrapv1beta2.KairosConfigSpec{
			Role:              "control-plane",
			Distribution:      distribution,
			KubernetesVersion: kcp.Spec.Version,
		},
	}

	// If there's a template, merge its spec. This replaces kairosConfig.Spec
	// wholesale, so the HA wiring below (role, SingleNode, token ref, VIP) MUST
	// run AFTER this block to stay authoritative.
	if kcp.Spec.KairosConfigTemplate.Name != "" {
		template := &bootstrapv1beta2.KairosConfigTemplate{}
		templateKey := types.NamespacedName{
			Namespace: kcp.Namespace,
			Name:      kcp.Spec.KairosConfigTemplate.Name,
		}
		if err := r.Get(ctx, templateKey, template); err != nil {
			return nil, fmt.Errorf("failed to get KairosConfigTemplate: %w", err)
		}
		// ADR 0016: never build a control-plane Machine from a kubeadm worker
		// spec, whatever distribution would be stamped on it.
		if template.Spec.Template.Spec.Distribution == kcpUnsupportedDistributionKubeadm {
			return nil, fmt.Errorf("refusing to create a control-plane Machine: KairosConfigTemplate %q has distribution kubeadm: %w",
				template.Name, errDistributionHeld)
		}
		// Merge template spec
		kairosConfig.Spec = template.Spec.Template.Spec
		kairosConfig.Spec.Role = "control-plane"
		kairosConfig.Spec.Distribution = distribution
		kairosConfig.Spec.KubernetesVersion = kcp.Spec.Version
	}

	// HA wiring (ADR 0005 Phase 3). The role decides single/init/join; SingleNode
	// is kept in sync for back-compat with templates that still branch on it
	// (KD-39 retires it in v1beta3). The bootstrap renderer reads ControlPlaneRole
	// only when Role == "control-plane" (CPR-INV-1), which holds here.
	r.applyControlPlaneHASpec(&kairosConfig.Spec, kcp, cluster, role)
	log.Info("Assigned control-plane role", "role", role, "singleNode", kairosConfig.Spec.SingleNode)

	// KD-91: the name the node will get, from the spec this create stamps,
	// recorded on the Machine below. Refused before anything exists if it
	// cannot name a node.
	nodeName, err := nodeNameRecordFor(&kairosConfig.Spec, machineName)
	if err != nil {
		return nil, err
	}

	if joinTokenID != "" {
		kairosConfig.Annotations = map[string]string{k0sJoinTokenIDAnnotation: joinTokenID}
	}

	// The name is fresh, so an existing KairosConfig of that name belongs to
	// something else: never adopt it. (ADR 0013's restamp of a KairosConfig a
	// partial create had left behind went with the index names: a failed create
	// now deletes what it made, and the retry stamps a new KairosConfig with the
	// current token ID.)
	if err := r.Create(ctx, kairosConfig); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, nameTakenError("KairosConfig", machineName, err)
		}
		return nil, err
	}
	created := createdObjects{kairosConfig}

	// Create infrastructure machine (clone from template)
	infraMachine, err := r.createInfrastructureMachine(ctx, log, kcp, cluster, machineName)
	if err != nil {
		return nil, created.cleanup(ctx, log, r.Client, fmt.Errorf("failed to create infrastructure machine: %w", err))
	}
	created = append(created, infraMachine)

	// Create Machine
	// machineTemplate.metadata is documented as "metadata to apply to created
	// Machines", and this is the object it names. CAPI's Machine controller
	// reads machine.Labels, and nothing else, to decide which labels to sync
	// onto the Node (util/labels.GetManagedLabels), so a label that stops here
	// never reaches the node it was written for.
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        machineName,
			Namespace:   kcp.Namespace,
			Labels:      controlPlaneMachineLabels(kcp, cluster.Name),
			Annotations: controlPlaneMachineAnnotations(kcp),
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(kcp, controlplanev1beta2.GroupVersion.WithKind("KairosControlPlane")),
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster.Name,
			Version:     kcp.Spec.Version,
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: bootstrapv1beta2.GroupVersion.Group,
					Kind:     "KairosConfig",
					Name:     kairosConfig.Name,
				},
			},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infraMachine.GetObjectKind().GroupVersionKind().Group,
				Kind:     infraMachine.GetObjectKind().GroupVersionKind().Kind,
				Name:     infraMachine.GetName(),
			},
		},
	}

	// CAPI reads the drain deadline off the Machine, not off the control plane,
	// so machineTemplate.nodeDrainTimeout has to be carried across here or it
	// does nothing (KCP does the same in its own machine spec).
	applyNodeDrainTimeout(&machine.Spec, kcp)

	// HA (ADR 0005 §E.3): stamp the etcd-leave pre-terminate hook on k0s HA
	// control-plane Machines so CAPI pauses termination after drain (node still
	// up) until the controller has driven a clean `k0s etcd leave`. Only k0s
	// init/join are hooked — single-node has no etcd cluster and k3s has no
	// supported member-remove (KD-5d). The empty annotation value is the CAPI
	// convention for a hook awaiting external completion.
	if machine.Annotations == nil {
		machine.Annotations = map[string]string{}
	}
	if shouldStampEtcdLeaveHook(distribution, role) {
		machine.Annotations[etcdLeaveHookAnnotation()] = ""
	}
	// KD-91: every control-plane Machine records its node name, in the same
	// Create as the hook. The etcd leave looks the member up by it, not by the
	// KairosConfig, which can change or be gone by then.
	machine.Annotations[renderedNodeNameAnnotation] = nodeName

	if err := r.Create(ctx, machine); err != nil {
		if apierrors.IsAlreadyExists(err) {
			err = nameTakenError("Machine", machineName, err)
		}
		return nil, created.cleanup(ctx, log, r.Client, fmt.Errorf("failed to create Machine %s: %w", machineName, err))
	}
	return machine, nil
}

// machineInfraTemplate resolves the KCP's infrastructure machine template.
func (r *KairosControlPlaneReconciler) machineInfraTemplate(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane) (*unstructured.Unstructured, error) {
	infraRef := kcp.Spec.MachineTemplate.ResolvedInfrastructureRef()

	// The namespace handling below is legacy-only, and that is not a
	// regression. The v1beta2 contract's reference form carries no namespace at
	// all, so a reference through machineTemplate.spec.infrastructureRef is in
	// this KairosControlPlane's own namespace by construction and there is
	// nothing to default or to refuse.
	if infraRef.FromLegacyField {
		// CAPI convention: a reference that omits the namespace resolves in the
		// owner's namespace. clusterctl cluster templates routinely rely on this
		// and leave it unset — the Kairos fleet provider's cluster-template.yaml
		// does. Passing an empty namespace straight through makes the template
		// lookup fail with "an empty namespace may not be set when a resource name
		// is provided", which surfaces only as a failed control-plane machine.
		// infraRef is a value copy, so this does not mutate the KCP spec.
		if infraRef.Namespace == "" {
			infraRef.Namespace = kcp.Namespace
		}
		// A template in another namespace is refused here as well as at admission,
		// in case the webhook was not in the path: cloning it would copy another
		// namespace's machine template into this cluster.
		if infraRef.Namespace != kcp.Namespace {
			return nil, fmt.Errorf("machineTemplate.infrastructureRef names namespace %q: cross-namespace references are not allowed, the template must be in namespace %q",
				infraRef.Namespace, kcp.Namespace)
		}
	}

	// Resolve the reference to the template object. Which spec field it came
	// from decides how: the v1beta2 form has no version, so the version is
	// looked up from the referenced CRD's contract labels.
	return r.resolveInfraTemplate(ctx, kcp, infraRef)
}

func (r *KairosControlPlaneReconciler) createInfrastructureMachine(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machineName string) (client.Object, error) {
	templateObj, err := r.machineInfraTemplate(ctx, kcp)
	if err != nil {
		return nil, err
	}
	infraRef := kcp.Spec.MachineTemplate.ResolvedInfrastructureRef()

	// Same metadata the Machine gets, from the same two helpers, so the pair
	// cannot drift apart again.
	labels := controlPlaneMachineLabels(kcp, cluster.Name)
	annotations := controlPlaneMachineAnnotations(kcp)

	// Clone infrastructure machine using the helper
	infraMachine, err := infrastructure.CloneInfrastructureMachineFromTemplate(
		ctx,
		r.Client,
		r.Scheme,
		templateObj,
		machineName,
		kcp.Namespace,
		labels,
		annotations,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to clone infrastructure machine: %w", err)
	}

	// Set owner reference
	if err := controllerutil.SetControllerReference(kcp, infraMachine, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference: %w", err)
	}

	// Create the infrastructure machine. The name is fresh (ADR 0015 PR-4), so
	// an existing object of that name is not ours to adopt.
	if err := r.Create(ctx, infraMachine); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, nameTakenError(infraRef.Kind, machineName, err)
		}
		return nil, fmt.Errorf("failed to create infrastructure machine: %w", err)
	}

	log.Info("Created infrastructure machine", "kind", infraRef.Kind, "name", machineName)
	return infraMachine, nil
}

func (r *KairosControlPlaneReconciler) getControlPlaneMachines(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) ([]*clusterv1.Machine, error) {
	selector := labels.SelectorFromSet(map[string]string{
		clusterv1.ClusterNameLabel:         cluster.Name,
		clusterv1.MachineControlPlaneLabel: "",
	})

	machineList := &clusterv1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(kcp.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}

	machines := make([]*clusterv1.Machine, 0, len(machineList.Items))
	for i := range machineList.Items {
		machine := &machineList.Items[i]
		// Check if this machine is owned by this KCP
		ownerRef := metav1.GetControllerOf(machine)
		if ownerRef != nil && ownerRef.Kind == "KairosControlPlane" && ownerRef.Name == kcp.Name {
			machines = append(machines, machine)
		}
	}

	return machines, nil
}

func (r *KairosControlPlaneReconciler) machineMatchesVersion(machine *clusterv1.Machine, desiredVersion string) bool {
	if machine.Spec.Version == "" {
		return false
	}
	return machine.Spec.Version == desiredVersion
}

func (r *KairosControlPlaneReconciler) selectMachineForDeletion(machines []*clusterv1.Machine, outdatedMachines []*clusterv1.Machine) *clusterv1.Machine {
	if len(outdatedMachines) > 0 {
		return outdatedMachines[0]
	}
	if len(machines) == 0 {
		return nil
	}
	// Delete the newest machine for scale down to reduce churn on older nodes
	return machines[len(machines)-1]
}

// deleteControlPlaneMachine is the KCP-initiated delete of one control-plane
// Machine (rollout replacement and scale-down). It refuses while the workload
// identity is frozen (ADR 0015 PR-2), and while guard holds membership
// changes because of the distribution (ADR 0016). Callers check both first;
// these checks keep them in force even for a caller that did not.
// Whole-cluster teardown deletes through drainOwnedMachines and is not
// affected.
func (r *KairosControlPlaneReconciler) deleteControlPlaneMachine(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, guard distributionGuard, target *clusterv1.Machine) error {
	if err := errIfIdentityFrozen(kcp, "delete control-plane Machine "+target.Name); err != nil {
		return err
	}
	if err := guard.errIfHeld("delete control-plane Machine " + target.Name); err != nil {
		return err
	}
	return r.Delete(ctx, target)
}

// setHAConditions surfaces the two HA-specific conditions (ADR 0005 Phase 3) on
// a multi-replica control plane. They are no-ops for single-node clusters.
//
//   - ControlPlaneJoinedCondition: True once readyReplicas == desiredReplicas;
//     False(Info, "n/N joined") while scaling up.
//   - AvailableCondition: marked False(Warning, WaitingForVIPOrExternalEndpoint)
//     when an HA control plane on non-KubeVirt infra has neither a spec.ha.vip
//     block nor an already-populated control-plane endpoint — it then has no
//     stable floatable endpoint. CAPK is exempt (its LB Service is the
//     endpoint). This does not block reconciliation; it is operator guidance.
func (r *KairosControlPlaneReconciler) setHAConditions(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, endpointReady bool) {
	desiredReplicas := int32(1)
	if kcp.Spec.Replicas != nil {
		desiredReplicas = *kcp.Spec.Replicas
	}
	if desiredReplicas <= 1 {
		return // single-node: no HA conditions.
	}

	if kcp.Status.ReadyReplicas >= desiredReplicas {
		conditions.MarkTrue(kcp, controlplanev1beta2.ControlPlaneJoinedCondition)
	} else {
		conditions.MarkFalse(kcp, controlplanev1beta2.ControlPlaneJoinedCondition,
			controlplanev1beta2.ControlPlaneJoiningReason, clusterv1.ConditionSeverityInfo,
			"%d/%d control-plane members joined", kcp.Status.ReadyReplicas, desiredReplicas)
	}

	// VIP/endpoint warning: the controller CAN see the infra kind here (unlike
	// the webhook), so it gates on it. CAPK uses its built-in LoadBalancer
	// Service and is exempt. A populated endpoint (operator chose external LB)
	// also satisfies the requirement.
	hasVIP := kcp.Spec.HA != nil && kcp.Spec.HA.VIP != nil
	if !isKubevirtControlPlane(kcp) && !hasVIP && !endpointReady {
		conditions.MarkFalse(kcp, controlplanev1beta2.AvailableCondition,
			controlplanev1beta2.WaitingForVIPOrExternalEndpointReason, clusterv1.ConditionSeverityWarning,
			"HA control plane (replicas=%d) has no spec.ha.vip and no control-plane endpoint yet; "+
				"set spec.ha.vip for kube-vip, or point the InfraCluster endpoint at an external load balancer",
			desiredReplicas)
	}

	// EtcdHealthyCondition (ADR 0005 §E.4): derived from the node-reported
	// etcd-status Secret's healthy+voting member count against the quorum
	// minimum. Best-effort — a transient Secret read error leaves the condition
	// unchanged rather than failing the reconcile.
	etcdStatus, err := r.readEtcdStatus(ctx, cluster)
	if err != nil {
		return
	}
	voting := etcdVotingHealthyCount(etcdStatus)
	quorum := desiredReplicas/2 + 1
	switch {
	case int32(voting) >= desiredReplicas:
		conditions.MarkTrue(kcp, controlplanev1beta2.EtcdHealthyCondition)
	case int32(voting) > quorum:
		conditions.MarkFalse(kcp, controlplanev1beta2.EtcdHealthyCondition,
			controlplanev1beta2.EtcdQuorumDegradedReason, clusterv1.ConditionSeverityInfo,
			"%d/%d etcd members healthy", voting, desiredReplicas)
	default: // at or below the (N/2)+1 quorum minimum (also the not-yet-formed window)
		conditions.MarkFalse(kcp, controlplanev1beta2.EtcdHealthyCondition,
			controlplanev1beta2.EtcdQuorumAtRiskReason, clusterv1.ConditionSeverityWarning,
			"%d/%d etcd members healthy — at or below the quorum minimum ((N/2)+1=%d)",
			voting, desiredReplicas, quorum)
	}
}

func (r *KairosControlPlaneReconciler) updateStatus(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) error {
	machines, err := r.getControlPlaneMachines(ctx, kcp, cluster)
	if err != nil {
		return err
	}

	kcp.Status.Replicas = int32(len(machines))

	// With the InPlace strategy a machine on spec.version can still be outdated:
	// being updated, or on another image than the template names. A template
	// that cannot be read counts every machine as not updated.
	inPlace := inPlaceStrategy(kcp)
	var desiredImage map[string]interface{}
	var desiredImageErr error
	if inPlace {
		desiredImage, desiredImageErr = r.desiredOSImage(ctx, kcp)
	}

	readyReplicas := int32(0)
	updatedReplicas := int32(0)
	availableReplicas := int32(0)
	for _, machine := range machines {
		// Check if machine is ready (has NodeRef)
		if machine.Status.NodeRef.IsDefined() {
			readyReplicas++
		}

		// Check if machine is updated (matches desired version)
		if machine.Spec.Version != "" && machine.Spec.Version == kcp.Spec.Version &&
			(!inPlace || (desiredImageErr == nil && r.inPlaceUpToDate(ctx, kcp, machine, desiredImage))) {
			updatedReplicas++
		}

		// Available = ready (NodeRef set), Running phase, and not being deleted.
		if machine.Status.NodeRef.IsDefined() &&
			machine.Status.Phase == string(clusterv1.MachinePhaseRunning) &&
			machine.DeletionTimestamp.IsZero() {
			availableReplicas++
		}
	}

	// unavailableReplicas is measured against DESIRED, not the actual machine
	// count (ADR 0005 §E.4). During an add-before-remove surge the actual count
	// transiently exceeds desired; counting every non-Running machine then
	// double-counted the surge node as unavailable. Contract semantics:
	// unavailable = replicas not available toward the desired spec, floored at 0.
	desiredReplicas := int32(1)
	if kcp.Spec.Replicas != nil {
		desiredReplicas = *kcp.Spec.Replicas
	}
	unavailableReplicas := desiredReplicas - availableReplicas
	if unavailableReplicas < 0 {
		unavailableReplicas = 0
	}

	// ReadyReplicas should only be counted when NodeRef is actually set
	// This ensures the Cluster controller can properly evaluate control plane readiness
	// We do NOT artificially count machines as ready replicas without NodeRef, as this
	// creates reconcile loops and confuses the Cluster controller

	// Always set ReadyReplicas, even when it's 0, to ensure it's not null in the API
	// The Cluster controller checks this field, and null vs 0 can cause issues
	kcp.Status.ReadyReplicas = readyReplicas
	kcp.Status.UpdatedReplicas = updatedReplicas
	kcp.Status.UnavailableReplicas = unavailableReplicas
	kcp.Status.AvailableReplicas = availableReplicas

	// status.version reports the observed control-plane version. It is part of the
	// CAPI control-plane contract and is read by CAPI core's ControlPlaneIsStable
	// preflight, which gates worker MachineDeployment scale-up: an unset (or
	// mismatched) status.version reads as "the control plane is upgrading", so the
	// preflight blocks every worker forever. The Kairos control plane runs at
	// spec.version once provisioned (there is no in-place minor upgrade to track),
	// so reflect spec.version as soon as a member is ready; leaving it empty while
	// no member is ready correctly reads as "not yet stable".
	if readyReplicas > 0 {
		if !inPlace {
			kcp.Status.Version = kcp.Spec.Version
		} else if lowest, ok := lowestMachineVersion(machines); ok {
			kcp.Status.Version = lowest
		}
		// Otherwise a machine's version cannot be read, and it could be the
		// lowest: status.version keeps what it last reported.
	}

	selector := labels.SelectorFromSet(map[string]string{
		clusterv1.ClusterNameLabel:         cluster.Name,
		clusterv1.MachineControlPlaneLabel: "",
	})
	kcp.Status.Selector = selector.String()

	// Log status field updates for debugging
	log.Info("Updated control plane status fields",
		"readyReplicas", readyReplicas,
		"updatedReplicas", updatedReplicas,
		"unavailableReplicas", unavailableReplicas,
		"replicas", kcp.Status.Replicas)

	// Mark as initialized if we have at least one ready replica (NodeRef set)
	// OR if kubeconfig exists (control plane is functional even without NodeRef)
	// The Cluster controller checks status.Initialized to set ControlPlaneInitialized condition
	// Note: We set Initialized=true when kubeconfig exists to allow the Machine controller
	// to connect and set NodeRef, even if ReadyReplicas is still 0
	if readyReplicas > 0 && !kcp.Status.Initialized {
		kcp.Status.Initialized = true
		log.Info("Control plane initialized (NodeRef set)", "readyReplicas", readyReplicas)
	} else if readyReplicas == 0 && !kcp.Status.Initialized {
		// Check if kubeconfig exists - if so, mark as initialized even without NodeRef
		// This allows the Machine controller to connect and set NodeRef
		secretName := fmt.Sprintf("%s-kubeconfig", cluster.Name)
		secretKey := types.NamespacedName{
			Name:      secretName,
			Namespace: cluster.Namespace,
		}
		secret := &corev1.Secret{}
		if err := r.Get(ctx, secretKey, secret); err == nil {
			if kubeconfig, ok := secret.Data["value"]; ok && len(kubeconfig) > 0 {
				kcp.Status.Initialized = true
				log.Info("Control plane initialized (kubeconfig exists, NodeRef pending)", "readyReplicas", readyReplicas)
			}
		}
	} else if kcp.Status.Initialized && readyReplicas > 0 {
		// Ensure Initialized stays true when we have ready replicas
		// This handles the case where Initialized was set early (via kubeconfig)
		// and now we have NodeRef set
		log.V(4).Info("Control plane already initialized, readyReplicas confirmed", "readyReplicas", readyReplicas)
	}

	// Set initialization.controlPlaneInitialized for the CAPI v1beta2 contract.
	// This field is used by the Cluster controller to set ControlPlaneInitialized.
	if kcp.Status.Initialization.ControlPlaneInitialized == nil || *kcp.Status.Initialization.ControlPlaneInitialized != kcp.Status.Initialized {
		initialized := kcp.Status.Initialized
		kcp.Status.Initialization.ControlPlaneInitialized = &initialized
		log.V(4).Info("Updated control plane initialization status",
			"controlPlaneInitialized", initialized)
	}

	return nil
}

// observeKubeconfigSecret was removed with ADR 0011 PR-2. Its "any non-empty
// value is ready" posture (G8) is exactly the trust the ADR reverses: the
// management side must not accept a node-written kubeconfig verbatim. Its
// responsibilities are now split across reconcileKubeconfig (the single owner of
// the contract Secret's content and of KubeconfigReadyCondition) and
// markWaitingForNodePush (the absent/empty waiting + escalation + SSH-fallback
// deference), both in kubeconfig_publish.go.

// ensureProviderIDOnNodes and getInfrastructureProviderID were deleted in
// PR-8 of the KD-3b sequence. The in-VM cloud-config now owns setting
// Node.Spec.ProviderID (kubelet --provider-id flag for k3s, systemd
// ExecStartPre drop-in, on-VM self-discovery script, and a post-bootstrap
// `kubectl patch` fallback — all rendered by internal/bootstrap/templates).
// The CAPI core Machine controller then matches Node.Spec.ProviderID to
// Machine.Spec.ProviderID to populate Machine.Status.NodeRef. The
// controlplane reconciler no longer needs to perform the patch itself.

// getNodeIP, extractIPFromUnstructured, getKubevirtVMIIP have been relocated
// to infra_lookup.go (PR-8 of the KD-3b sequence).

func isKubevirtMachine(machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}

	kind := machine.Spec.InfrastructureRef.Kind
	return kind == "KubevirtMachine" || kind == "KubeVirtMachine"
}

func isKubevirtControlPlane(kcp *controlplanev1beta2.KairosControlPlane) bool {
	if kcp == nil {
		return false
	}
	kind := kcp.Spec.MachineTemplate.ResolvedInfrastructureRef().Kind
	return kind == "KubevirtMachineTemplate" || kind == "KubeVirtMachineTemplate"
}

func controlPlaneLBServiceName(clusterName string) string {
	return fmt.Sprintf("%s-%s", clusterName, controlPlaneLBServiceSuffix)
}

// updateClusterStatus is retained as the hook for Cluster-status side effects of
// control-plane readiness.
//
// KD-12: this controller MUST NOT write Cluster.Spec.ControlPlaneEndpoint. The
// infrastructure provider populates <Infra>Cluster.Spec.ControlPlaneEndpoint,
// CAPI core copies it into Cluster.Spec.ControlPlaneEndpoint, and this
// control-plane provider only reads. See ADR 0003.
//
// The former CAPK kubeconfig-server rewrite lived here; it was removed with
// ADR 0011 PR-2. The server URL is now forced by the publish path
// (reconcileKubeconfig -> sanitizer S5), so there is nothing to retarget
// after the fact and no reason to r.Update the contract Secret here.
func (r *KairosControlPlaneReconciler) updateClusterStatus(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) error {
	// Note: We do NOT update Cluster status conditions here.
	// The Cluster controller manages ControlPlaneInitialized and ControlPlaneReady conditions
	// based on the control plane's status.Initialized and ReadyReplicas fields.
	// Attempting to set these conditions directly causes reconcile loops and conflicts.
	return nil
}

func (r *KairosControlPlaneReconciler) reconcileControlPlaneLB(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) error {
	if cluster == nil {
		return nil
	}

	service, err := r.ensureControlPlaneLBService(ctx, log, kcp, cluster)
	if err != nil {
		return err
	}

	if err := r.ensureControlPlaneLBEndpoints(ctx, log, kcp, cluster, service.Name); err != nil {
		return err
	}

	return nil
}

func (r *KairosControlPlaneReconciler) ensureControlPlaneLBService(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) (*corev1.Service, error) {
	serviceName := controlPlaneLBServiceName(cluster.Name)
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: cluster.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		if service.Labels == nil {
			service.Labels = map[string]string{}
		}
		service.Labels[clusterv1.ClusterNameLabel] = cluster.Name

		service.Spec.Type = corev1.ServiceTypeLoadBalancer
		service.Spec.Selector = nil
		service.Spec.Ports = []corev1.ServicePort{
			{
				Name:       "k8s-api",
				Protocol:   corev1.ProtocolTCP,
				Port:       6443,
				TargetPort: intstr.FromInt(6443),
			},
		}

		return controllerutil.SetControllerReference(kcp, service, r.Scheme)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to ensure control plane LoadBalancer service: %w", err)
	}

	return service, nil
}

func (r *KairosControlPlaneReconciler) ensureControlPlaneLBEndpoints(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, serviceName string) error {
	endpoints := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: cluster.Namespace,
		},
	}

	machines, err := r.getControlPlaneMachines(ctx, kcp, cluster)
	if err != nil {
		return fmt.Errorf("failed to list control plane machines: %w", err)
	}

	addresses := make([]corev1.EndpointAddress, 0, len(machines))
	for _, machine := range machines {
		if !isKubevirtMachine(machine) {
			continue
		}
		ip, err := r.getKubevirtVMIIP(ctx, log, machine)
		if apierrors.IsForbidden(err) {
			// Not "no IP yet": the controller may not read VMIs at all, so this
			// backend will never be added and the API load balancer stays empty.
			// That used to be logged only at V(4), which is how a missing RBAC
			// rule under clusterctl went unnoticed. Report it at the default level.
			log.Error(err, "Cannot read the VirtualMachineInstance for the control-plane load balancer; check the control-plane manager's RBAC",
				"machine", machine.Name)
			continue
		}
		if err != nil || ip == "" {
			log.V(4).Info("No VMI IP yet for control plane endpoint", "machine", machine.Name, "error", err)
			continue
		}
		addresses = append(addresses, corev1.EndpointAddress{IP: ip})
	}

	subsets := []corev1.EndpointSubset{}
	if len(addresses) > 0 {
		subsets = []corev1.EndpointSubset{
			{
				Addresses: addresses,
				Ports: []corev1.EndpointPort{
					{
						Name:     "k8s-api",
						Port:     6443,
						Protocol: corev1.ProtocolTCP,
					},
				},
			},
		}
	}

	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, endpoints, func() error {
		if endpoints.Labels == nil {
			endpoints.Labels = map[string]string{}
		}
		endpoints.Labels[clusterv1.ClusterNameLabel] = cluster.Name
		endpoints.Subsets = subsets
		return controllerutil.SetControllerReference(kcp, endpoints, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("failed to ensure control plane endpoints: %w", err)
	}

	return nil
}

func (r *KairosControlPlaneReconciler) getControlPlaneLBEndpoint(ctx context.Context, log logr.Logger, cluster *clusterv1.Cluster) (string, int32, error) {
	return controlPlaneLBEndpoint(ctx, r.Client, cluster)
}

// controlPlaneLBEndpoint reads the CAPK control-plane LoadBalancer Service and
// returns its (host, port). Extracted as a free function so both the reconciler
// method above and the kubeconfig publish path's resolveExpectedServer (which
// also runs from the SSH-fallback reconciler) can share it without a
// KairosControlPlaneReconciler receiver.
func controlPlaneLBEndpoint(ctx context.Context, c client.Client, cluster *clusterv1.Cluster) (string, int32, error) {
	serviceName := controlPlaneLBServiceName(cluster.Name)
	service := &corev1.Service{}
	if err := c.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: cluster.Namespace}, service); err != nil {
		return "", 0, err
	}

	host := ""
	if len(service.Status.LoadBalancer.Ingress) > 0 {
		ingress := service.Status.LoadBalancer.Ingress[0]
		if ingress.IP != "" {
			host = ingress.IP
		} else if ingress.Hostname != "" {
			host = ingress.Hostname
		}
	}
	if host == "" && len(service.Spec.ExternalIPs) > 0 {
		host = service.Spec.ExternalIPs[0]
	}

	port := int32(6443)
	for _, svcPort := range service.Spec.Ports {
		if svcPort.Port != 0 {
			port = svcPort.Port
			break
		}
	}

	return host, port, nil
}

// The former updateKubeconfigServerToNodeIP / ensureKubeconfigServer /
// ensureKubeconfigSecretMetadata helpers were removed with ADR 0011 PR-2. The
// server URL is no longer patched into node-written bytes after the fact: the
// publish path (kubeconfig_publish.go) forces the server the controller already
// knows via the sanitizer's S5 rebuild, and owns the contract Secret's metadata
// (controller owner = the KCP), so an after-the-fact r.Update is both
// unnecessary and unsafe.

// triggerClusterReconciliation updates a Cluster annotation to trigger Cluster controller reconciliation
// This is needed because the Cluster controller watches Cluster resources, not ControlPlane resources directly.
// When KCP status.Initialized changes, we update the Cluster annotation to ensure the Cluster controller
// reconciles promptly and sets the ControlPlaneInitialized condition.
func (r *KairosControlPlaneReconciler) triggerClusterReconciliation(ctx context.Context, log logr.Logger, cluster *clusterv1.Cluster) error {
	if cluster == nil {
		return fmt.Errorf("cluster is nil")
	}

	// Re-fetch the cluster to ensure we have the latest version
	clusterKey := types.NamespacedName{
		Name:      cluster.Name,
		Namespace: cluster.Namespace,
	}
	clusterToUpdate := &clusterv1.Cluster{}
	if err := r.Get(ctx, clusterKey, clusterToUpdate); err != nil {
		return fmt.Errorf("failed to re-fetch cluster: %w", err)
	}

	// Update annotation with current timestamp to trigger reconciliation
	// The Cluster controller watches Cluster resources, so any change triggers reconciliation
	annotationKey := "controlplane.cluster.x-k8s.io/status-initialized-timestamp"
	timestamp := time.Now().UTC().Format(time.RFC3339)

	// Only update if annotation doesn't exist or has changed
	// This prevents unnecessary updates and potential reconcile loops
	if clusterToUpdate.Annotations == nil {
		clusterToUpdate.Annotations = make(map[string]string)
	}
	currentTimestamp := clusterToUpdate.Annotations[annotationKey]
	if currentTimestamp == timestamp {
		// Already set to current timestamp, no need to update
		return nil
	}

	clusterToUpdate.Annotations[annotationKey] = timestamp
	if err := r.Update(ctx, clusterToUpdate); err != nil {
		if apierrors.IsConflict(err) {
			// Conflict is fine - Cluster controller is reconciling, which is what we want
			log.V(4).Info("Conflict updating Cluster annotation (expected), Cluster controller is reconciling", "cluster", cluster.Name)
			return nil
		}
		return fmt.Errorf("failed to update Cluster annotation: %w", err)
	}

	log.V(4).Info("Triggered Cluster reconciliation via annotation", "cluster", cluster.Name, "annotation", annotationKey)
	return nil
}

// reconcileDelete drains the CAPI Machines owned by this KairosControlPlane
// before removing the finalizer. Stripping the finalizer with live owned
// Machines still attached causes the parent Cluster to disappear with
// orphaned children, which is the failure mode that produced KD-4: the CAPI
// machine.cluster.x-k8s.io finalizer never cleared because the Machine
// controller could not find its parent Cluster, requiring a manual
// `kubectl patch --type=json` to unblock.
//
// KairosConfig and the infrastructure Machine are NOT deleted directly --
// they cascade via the CAPI Machine's OwnerReferences (KD-11 keeps the
// Machine as the controller of both children). Deleting them here would
// race with the CAPI Machine controller's own delete flow.
//
// Returns (result, skipPatch, err). When skipPatch is true the caller MUST
// bypass the deferred Patch -- this path has already finalized the object
// via a bare r.Update and a follow-up Patch would race with apiserver GC.
func (r *KairosControlPlaneReconciler) reconcileDelete(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane) (ctrl.Result, bool, error) {
	// ADR 0005 §E.3 (LOAD-BEARING): strip the etcd-leave pre-terminate hook from
	// every owned Machine BEFORE draining. The hook pauses CAPI termination, and
	// only the non-delete-path sweep (reconcileMachines) removes it during normal
	// operation — so on whole-cluster teardown it would deadlock the drain.
	// Teardown discards etcd wholesale, so no per-member leave is needed.
	if err := stripEtcdLeaveHooks(ctx, r.Client, kcp); err != nil {
		log.Error(err, "Failed to strip etcd-leave pre-terminate hooks during teardown",
			"kcp", kcp.Name, "namespace", kcp.Namespace, "uid", kcp.UID)
		return ctrl.Result{}, false, err
	}
	remaining, err := drainOwnedMachines(ctx, r.Client, kcp)
	if err != nil {
		log.Error(err, "Failed to drain owned Machines",
			"kcp", kcp.Name, "namespace", kcp.Namespace, "uid", kcp.UID)
		return ctrl.Result{}, false, err
	}
	if remaining > 0 {
		log.Info("Waiting for owned Machines to be reaped before removing KCP finalizer",
			"kcp", kcp.Name, "namespace", kcp.Namespace, "remaining", remaining)
		// Non-terminal requeue: let the deferred Patch flush
		// observedGeneration/conditions while we wait for the drain.
		return ctrl.Result{RequeueAfter: kcpDeleteRequeueAfter}, false, nil
	}

	// Terminal step: remove the finalizer with a bare r.Update. The patch
	// helper is bypassed via skipPatch=true so the deferred closure in
	// Reconcile does not race apiserver GC once the last finalizer drops.
	// (KD-4, per maintainer-confirmed plan.)
	controllerutil.RemoveFinalizer(kcp, controlplanev1beta2.KairosControlPlaneFinalizer)
	// Drop the in-memory identity recheck entry (ADR 0015 PR-2) with the KCP.
	r.forgetIdentityCheck(kcp)
	if err := r.Update(ctx, kcp); err != nil {
		if apierrors.IsNotFound(err) {
			// Object already gone -- nothing to do.
			return ctrl.Result{}, true, nil
		}
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, true, nil
}

// kcpDeleteRequeueAfter is the polling interval while waiting for owned
// Machines to be reaped during reconcileDelete. Short enough to be
// responsive, long enough to avoid hammering the apiserver while the CAPI
// Machine controller does its work.
const kcpDeleteRequeueAfter = 10 * time.Second

// SetupWithManager sets up the controller with the Manager.
func (r *KairosControlPlaneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&controlplanev1beta2.KairosControlPlane{}).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.machineToKairosControlPlane),
		).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.clusterToKairosControlPlane),
		).
		// OnlyMetadata: this watch exists to re-enqueue a KairosControlPlane when
		// a node pushes its kubeconfig Secret, and neither the predicate nor the
		// mapper needs the Secret body. A typed watch would make the manager's
		// cache hold every Secret in every watched namespace for the process
		// lifetime, data included, which on a shared management cluster means
		// every workload cluster's kubeconfig and Kamaji's CA key material.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.secretToKairosControlPlane),
			builder.OnlyMetadata,
			// KD-15-compliant predicate: filter by label, never by name
			// suffix. The previous strings.HasSuffix predicate matched
			// anything-kubeconfig, including unrelated workload-cluster
			// Secrets and any future tenant that happens to suffix with
			// -kubeconfig.
			//
			// Two shapes wake the reconcile (ADR 0011 step 11): the contract
			// Secret (type cluster.x-k8s.io/secret) and the controller-owned
			// staging Secret `<cluster>-kubeconfig-push` (type Opaque, marked
			// by the kubeconfig-push type label). Both carry the cluster-name
			// label, which is how secretToKairosControlPlane resolves them, so
			// the label alone selects both.
			//
			// The Type == ClusterSecretType half of this predicate is gone,
			// because PartialObjectMetadata carries no Type. It was only ever
			// a pre-filter: the mapper below resolves the named Cluster and
			// returns a request only when its controlPlaneRef is a
			// KairosControlPlane, so nothing else can be enqueued. The cost is
			// that a Secret which carries a cluster-name label but is neither
			// of the two shapes now reaches the mapper, where it pays one
			// cached Cluster read.
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetLabels()[clusterv1.ClusterNameLabel] != ""
			})),
		).
		Complete(r)
}

// machineToKairosControlPlane maps a Machine to its KairosControlPlane
func (r *KairosControlPlaneReconciler) machineToKairosControlPlane(ctx context.Context, o client.Object) []reconcile.Request {
	machine, ok := o.(*clusterv1.Machine)
	if !ok {
		return nil
	}

	// Check if it's a control plane machine
	if !util.IsControlPlaneMachine(machine) {
		return nil
	}

	// Find the owning KairosControlPlane
	ownerRef := metav1.GetControllerOf(machine)
	if ownerRef == nil {
		return nil
	}

	if ownerRef.Kind != "KairosControlPlane" || ownerRef.APIVersion != controlplanev1beta2.GroupVersion.String() {
		return nil
	}

	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Name:      ownerRef.Name,
				Namespace: machine.Namespace,
			},
		},
	}
}

// clusterToKairosControlPlane maps a Cluster to its KairosControlPlane
func (r *KairosControlPlaneReconciler) clusterToKairosControlPlane(ctx context.Context, o client.Object) []reconcile.Request {
	cluster, ok := o.(*clusterv1.Cluster)
	if !ok {
		return nil
	}

	ref := cluster.Spec.ControlPlaneRef
	if !ref.IsDefined() {
		return nil
	}

	if ref.Kind != "KairosControlPlane" {
		return nil
	}

	// In v1beta2 ControlPlaneRef carries only APIGroup (no version). Match on
	// the group; tolerate an empty APIGroup for older manifests that leaned on
	// the kind match alone.
	if ref.APIGroup != "" && ref.APIGroup != controlplanev1beta2.GroupVersion.Group {
		return nil
	}

	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Name:      ref.Name,
				Namespace: cluster.Namespace,
			},
		},
	}
}

// secretToKairosControlPlane maps a kubeconfig Secret to its KairosControlPlane.
// This ensures KCP reconciles when kubeconfig is pushed from the VM.
//
// KD-15-compliant: the cluster lookup uses the `cluster.x-k8s.io/cluster-name`
// label, not the legacy `strings.TrimSuffix(secret.Name, "-kubeconfig")`
// heuristic that would mis-match user-created secrets named *-kubeconfig.
func (r *KairosControlPlaneReconciler) secretToKairosControlPlane(ctx context.Context, o client.Object) []reconcile.Request {
	// Reads metadata only: the watch that feeds this mapper is OnlyMetadata, so
	// o is a *metav1.PartialObjectMetadata, not a *corev1.Secret.
	clusterName := o.GetLabels()[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		return nil
	}

	cluster := &clusterv1.Cluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: o.GetNamespace()}, cluster); err != nil {
		return nil
	}

	if !cluster.Spec.ControlPlaneRef.IsDefined() || cluster.Spec.ControlPlaneRef.Kind != "KairosControlPlane" {
		return nil
	}

	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Name:      cluster.Spec.ControlPlaneRef.Name,
				Namespace: o.GetNamespace(),
			},
		},
	}
}
