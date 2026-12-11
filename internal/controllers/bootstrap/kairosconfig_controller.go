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

package bootstrap

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	bootstraputil "k8s.io/cluster-bootstrap/token/util"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	bootstrapv1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/bootstrap/v1beta2"
	"github.com/kairos-io/cluster-api-provider-kairos/internal/bootstrap"
)

const controlPlaneLBServiceSuffix = "control-plane-lb"

var errLBEndpointNotReady = errors.New("control plane load balancer endpoint not ready")

// errTokenNotReady signals that a referenced join-token Secret does not exist
// yet, or does not yet hold the token this KairosConfig was issued (the
// controller has not written it). reconcileBootstrapData maps it to a timed
// requeue rather than a hard failure. (Formerly errK3sTokenNotReady; generalized
// for the Phase-3 control-plane-join token path — ADR 0005.)
var errTokenNotReady = errors.New("join token secret not ready")

// KairosConfigReconciler reconciles a KairosConfig object.
//
// MgmtEndpointResolver is the seam introduced by KD-33: the reconciler holds
// an adapter that turns a (KairosConfig, Cluster) tuple into the four-field
// management-endpoint bundle the renderer needs to emit the in-node
// kubeconfig-push block on CAPK control-plane Machines. In production
// (main.go) this is a kubeVirtTokenResolver wired off mgr.GetConfig().Host.
// In tests it can be a fake. The reconciler MUST tolerate the resolver
// returning (nil, nil) — that is the documented "disabled" signal, used by
// envtest setups and the out-of-cluster `go run` flow where the manager has
// no usable REST config to point nodes back at.
type KairosConfigReconciler struct {
	client.Client
	Scheme               *runtime.Scheme
	MgmtEndpointResolver ManagementEndpointResolver
	// JoinSources overrides the per-distribution worker JoinMaterialSource by
	// distribution name. It is optional: a nil map or a missing key uses the
	// built-in source over r.Client, so existing construction sites (main.go,
	// envtest, unit tests) need no change. P1 wires a "kubeadm" source here, which
	// needs dependencies only main.go has (cached/uncached management readers and
	// the on-demand workload-client factory).
	JoinSources map[string]JoinMaterialSource
	// Now is an injectable clock used by the kubeadm token-refresh hard cap
	// (ADR 0010 P1 item 7). Nil means time.Now; tests set it to drive the cap.
	Now func() time.Time
}

//+kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=kairosconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=kairosconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=kairosconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines;clusters,verbs=get;list;watch
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines/status;clusters/status,verbs=get;update;patch
// Infrastructure-provider access (KD-6: enumerated, no resource wildcard).
// getProviderID/reconcileBootstrapData read the infra Machine to discover the
// providerID and provisioning readiness — VSphereMachine, KubevirtMachine,
// DockerMachine (get). optionalInfraWatches sets up a Watch on VSphereMachine,
// KubevirtMachine, and Metal3Machine (list/watch) so a providerID update
// re-reconciles the owning KairosConfig — NOT DockerMachine (no Docker watch,
// so DockerMachine gets `get` only and no list/watch in the aggregated role).
// Metal3Machine is list/watched but never Get-ed by this controller: CAPM3 owns
// providerID, so getProviderID has no Metal3 case (ADR 0004); the control-plane
// getNodeIP path is what Gets Metal3Machine. No create/update/patch/delete on
// infra Machines from this controller.
// Read-only across the infrastructure group: the bootstrap controller inspects
// whichever infra machine backs the Machine to decide whether to wait for a
// providerID, and that kind is chosen by the user. See the note on the
// control-plane controller's marker.
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;list;watch
//+kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get
// Secrets: this controller writes and owns the bootstrap-data Secret (and the
// CAPK kubeconfig-push Secret). events lives in internal/controllers/shared
// (both managers need it). NOTE (KD-46 follow-up): the `delete` verb here is a
// blast-radius wart — no controller code issues an explicit client.Delete on a
// Secret (owned Secrets cascade via owner references). Dropping it needs a
// watch/cache redesign and is tracked as a follow-up, not this PR.
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// serviceaccounts/token + roles/rolebindings: the KubeVirt/CAPK management-
// endpoint resolver (management_endpoint_resolver.go, KD-33) mints a per-cluster
// ServiceAccount + namespaced Role/RoleBinding + TokenRequest so the workload
// cluster can reach the management apiserver. These grants are BOOTSTRAP-only;
// the control-plane manager creates no RBAC objects.
//+kubebuilder:rbac:groups="",resources=serviceaccounts;serviceaccounts/token,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch
// services: read-only — the bootstrap controller reads the control-plane LB
// Service to discover the management endpoint. The control-plane manager owns
// (creates/updates) that Service.
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// control-plane trust anchors (ADR 0010 P1): the kubeadm worker-join trust check
// reads the Cluster's control-plane object to verify the <cluster>-kubeconfig's
// controller-owner UID. Read-only, enumerated kinds — the P1 targets
// KamajiControlPlane and KubeadmControlPlane plus our own KairosControlPlane. This
// grant is REQUIRED even on a bootstrap-only (--controllers=bootstrap) Deployment,
// where the control-plane manager's RBAC is absent; without it the trust-check Get
// returns Forbidden and no kubeadm worker ever joins. An operator who widens the
// allowlist via --kubeadm-extra-controlplane-kinds MUST supply RBAC for that group
// themselves — we cannot grant kinds in groups we do not know at build time.
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kamajicontrolplanes;kubeadmcontrolplanes;kairoscontrolplanes,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop
//
// The function uses a single deferred patch.Helper.Patch to flush all spec and
// status mutations on the way out. The helper is created immediately after the
// initial Get so that even early-return paths (paused, no owner Machine, no
// Cluster) reconcile observedGeneration and conditions. This closes KD-14.
//
// Named returns (result, retErr) are required so the deferred closure can
// combine the patch error into the returned error via errors.Join.
func (r *KairosConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := ctrl.LoggerFrom(ctx)

	// Fetch the KairosConfig instance
	kairosConfig := &bootstrapv1beta2.KairosConfig{}
	if err := r.Get(ctx, req.NamespacedName, kairosConfig); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Initialize patch helper BEFORE any early returns so paused/no-owner/no-Cluster
	// paths still flush observedGeneration and condition transitions. (KD-14.)
	patchHelper, err := patch.NewHelper(kairosConfig, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Always update observedGeneration, including on early-return paths.
	kairosConfig.Status.ObservedGeneration = kairosConfig.Generation

	// patchOnExit lets reconcileDelete signal that it has already issued a bare
	// r.Update for the terminal finalizer-removal step and the deferred patch
	// MUST be skipped to avoid racing with the apiserver removing the object.
	// In commit 1 this is always true; commit 4 wires the skip path.
	patchOnExit := true
	defer func() {
		if !patchOnExit {
			return
		}
		if perr := patchHelper.Patch(ctx, kairosConfig); perr != nil {
			retErr = errors.Join(retErr, perr)
		}
	}()

	// Handle deletion. reconcileDelete signals via skipPatch=true when it
	// has just issued a bare r.Update for the terminal finalizer-remove
	// step -- the deferred Patch must be skipped to avoid racing the
	// apiserver removing the object.
	if !kairosConfig.DeletionTimestamp.IsZero() {
		res, skipPatch, derr := r.reconcileDelete(ctx, log, kairosConfig)
		if skipPatch {
			patchOnExit = false
		}
		return res, derr
	}

	// Add finalizer if needed. The deferred patch helper flushes the change;
	// no bare r.Update here. (controller-reconcile-safety skill.)
	controllerutil.AddFinalizer(kairosConfig, bootstrapv1beta2.KairosConfigFinalizer)

	// Check if paused. observedGeneration was already set above; the deferred
	// patch flushes it along with any condition changes a previous Reconcile
	// left in flight. FailureReason/FailureMessage are intentionally NOT
	// cleared on the paused path -- latched failure state still reflects the
	// last real observation and clears on the first successful post-resume
	// Reconcile.
	if kairosConfig.Spec.Pause {
		log.Info("KairosConfig is paused, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	// Find the owning Machine
	machine, err := util.GetOwnerMachine(ctx, r.Client, kairosConfig.ObjectMeta)
	if err != nil {
		log.Error(err, "Failed to get owner machine")
		return ctrl.Result{}, err
	}
	if machine == nil {
		log.Info("Machine Controller has not yet set OwnerRef")
		return ctrl.Result{}, nil
	}

	// Find the owning Cluster
	cluster, err := util.GetClusterFromMetadata(ctx, r.Client, machine.ObjectMeta)
	if err != nil {
		log.Error(err, "Failed to get cluster from machine metadata")
		return ctrl.Result{}, err
	}
	if cluster == nil {
		log.Info("Cluster is not available yet")
		return ctrl.Result{}, nil
	}

	// Respect Cluster.spec.paused and the cluster.x-k8s.io/paused annotation.
	// spec.Pause above is this provider's own per-object switch; this is the
	// CAPI one, and it is load-bearing for `clusterctl move`, which pauses the
	// Cluster, copies every object to the target management cluster, then
	// deletes the originals here. Rendering bootstrap data into a Secret in
	// that window races the move.
	//
	// Checked after the Cluster is resolved because that is what carries the
	// flag. CABPK uses paused.EnsurePausedCondition, which also surfaces a
	// Paused condition; it needs v1beta2 metav1.Conditions and these types
	// still carry v1beta1 clusterv1.Conditions, so adopt it with the
	// conditions migration (KD-13) rather than before it.
	if annotations.IsPaused(cluster, kairosConfig) {
		log.Info("Reconciliation is paused for this KairosConfig")
		return ctrl.Result{}, nil
	}

	// Wait for the cluster infrastructure to be provisioned before rendering
	// anything. This is the CAPI bootstrap-provider contract (CABPK gates on
	// the same field) and it is load-bearing here, not ceremony: CAPI's cluster
	// controller copies InfraCluster.spec.controlPlaneEndpoint into
	// Cluster.spec.controlPlaneEndpoint in the SAME reconcile pass that flips
	// status.initialization.infrastructureProvisioned, and the endpoint is
	// baked into the render (k0s api.sans, the kubeconfig `server:` rewrite in
	// push_kubeconfig). Rendering before that pass produced userdata with an
	// empty endpoint; because the node installs from the FIRST bootstrap
	// Secret it ever sees, a later regeneration with the correct endpoint is
	// too late — the control plane comes up with no VIP in its serving cert
	// and pushes `server: https://localhost:6443` into <cluster>-kubeconfig.
	// The Cluster watch added in SetupWithManager re-enqueues us the moment
	// the Cluster is provisioned, so this returns without a requeue.
	if !ptr.Deref(cluster.Status.Initialization.InfrastructureProvisioned, false) {
		log.Info("Cluster infrastructure is not ready, waiting")
		const msg = "Waiting for Cluster status.initialization.infrastructureProvisioned to be true"
		conditions.MarkFalse(kairosConfig, clusterv1.ReadyCondition, bootstrapv1beta2.WaitingForClusterInfrastructureReason, clusterv1.ConditionSeverityInfo, "%s", msg)
		conditions.MarkFalse(kairosConfig, bootstrapv1beta2.BootstrapReadyCondition, bootstrapv1beta2.WaitingForClusterInfrastructureReason, clusterv1.ConditionSeverityInfo, "%s", msg)
		conditions.MarkFalse(kairosConfig, bootstrapv1beta2.DataSecretAvailableCondition, bootstrapv1beta2.WaitingForClusterInfrastructureReason, clusterv1.ConditionSeverityInfo, "%s", msg)
		return ctrl.Result{}, nil
	}

	// Defence in depth for control-plane Machines: infrastructureProvisioned
	// being true normally implies the endpoint is already persisted (CAPI
	// writes spec before status), but an infrastructure provider that reports
	// provisioned without ever publishing an endpoint would otherwise let the
	// broken render through again. Workers are deliberately NOT gated: their
	// render tolerates an absent endpoint (generateCloudConfig simply leaves
	// serverAddress empty) and the CAPI Machine controller does not create
	// them before the control plane is initialized anyway.
	if resolveRole(kairosConfig, machine) == "control-plane" && !cluster.Spec.ControlPlaneEndpoint.IsValid() {
		log.Info("Cluster control plane endpoint is not set, waiting")
		const msg = "Waiting for the infrastructure provider to populate Cluster.spec.controlPlaneEndpoint"
		conditions.MarkFalse(kairosConfig, clusterv1.ReadyCondition, bootstrapv1beta2.WaitingForClusterInfrastructureReason, clusterv1.ConditionSeverityInfo, "%s", msg)
		conditions.MarkFalse(kairosConfig, bootstrapv1beta2.BootstrapReadyCondition, bootstrapv1beta2.WaitingForClusterInfrastructureReason, clusterv1.ConditionSeverityInfo, "%s", msg)
		conditions.MarkFalse(kairosConfig, bootstrapv1beta2.DataSecretAvailableCondition, bootstrapv1beta2.WaitingForClusterInfrastructureReason, clusterv1.ConditionSeverityInfo, "%s", msg)
		return ctrl.Result{}, nil
	}

	// Reconcile bootstrap data
	bootstrapResult, err := r.reconcileBootstrapData(ctx, log, kairosConfig, machine, cluster)
	if err != nil {
		// Mark conditions as false on error
		// Use "%s" as format string and pass error as argument to satisfy linter
		conditions.MarkFalse(kairosConfig, clusterv1.ReadyCondition, bootstrapv1beta2.BootstrapDataSecretGenerationFailedReason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.MarkFalse(kairosConfig, bootstrapv1beta2.BootstrapReadyCondition, bootstrapv1beta2.BootstrapDataSecretGenerationFailedReason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.MarkFalse(kairosConfig, bootstrapv1beta2.DataSecretAvailableCondition, bootstrapv1beta2.BootstrapDataSecretGenerationFailedReason, clusterv1.ConditionSeverityWarning, "%s", err.Error())

		kairosConfig.Status.FailureReason = bootstrapv1beta2.BootstrapDataSecretGenerationFailedReason
		kairosConfig.Status.FailureMessage = err.Error()
		kairosConfig.Status.Ready = false

		return ctrl.Result{}, nil
	}

	// If reconcileBootstrapData requested a requeue (e.g., waiting for providerID), return it
	if bootstrapResult.Requeue || bootstrapResult.RequeueAfter > 0 {
		return bootstrapResult, nil
	}

	// Mark conditions as true on success
	conditions.MarkTrue(kairosConfig, clusterv1.ReadyCondition)
	conditions.MarkTrue(kairosConfig, bootstrapv1beta2.BootstrapReadyCondition)
	conditions.MarkTrue(kairosConfig, bootstrapv1beta2.DataSecretAvailableCondition)

	// Clear failure fields on every successful exit so a transient missing
	// dependency (e.g. userPasswordSecretRef target Secret) does not latch
	// FailureReason/Message into a terminal state that blocks the CAPI Machine
	// controller from cloning the infrastructure Machine. (KD-14.)
	kairosConfig.Status.FailureReason = ""
	kairosConfig.Status.FailureMessage = ""

	// A kubeadm worker's bootstrap token is extended on its own clock until the
	// node joins, and revoked once it has. That is a scheduled revisit of a
	// KairosConfig whose bootstrap data is done, so it is requested here, after the
	// conditions above, rather than as a reconcileBootstrapData requeue, which
	// means "not done yet" and would skip them.
	return ctrl.Result{RequeueAfter: r.kubeadmTokenRecheck(kairosConfig, machine)}, nil
}

func (r *KairosConfigReconciler) reconcileBootstrapData(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine, cluster *clusterv1.Cluster) (ctrl.Result, error) {
	// Get providerID - it may not be available initially (before VM is created)
	// We allow bootstrap secret creation without providerID initially, then regenerate when providerID becomes available.
	// Metal3 (CAPM3) is an explicit exception: CAPM3 owns providerID end-to-end; we never embed it in the bootstrap
	// secret. Zeroing it here prevents the reconcile loop from treating CAPM3's post-registration providerID as a
	// "missing from secret" signal and triggering infinite regeneration. (ADR 0004.)
	currentProviderID := r.getProviderID(ctx, log, machine)
	if isMetal3Machine(machine) || isFleetMachine(machine) {
		// Metal3: CAPM3 owns providerID end-to-end. Fleet: the node is claimed after
		// bootstrap render and self-discovers providerID. Either way, do not embed it
		// in the secret (avoids the "missing from secret" regeneration loop).
		currentProviderID = ""
	}

	// Wait briefly for the infrastructure provider to publish a providerID, for
	// ANY provider rather than a hardcoded list of kinds.
	//
	// The rule is a property of the CAPI contract, not of a particular provider:
	// while the infra machine is not Ready the bootstrap secret must be created,
	// because the machine cannot be provisioned without it — waiting there would
	// deadlock. Once the infra machine IS Ready the providerID is imminent, so a
	// short requeue avoids baking a config that lacks it.
	//
	// Gating this on kind meant third-party providers skipped the wait entirely
	// and rendered a config with no providerID, which is exactly the window in
	// which a stale or fabricated value can win on the node.
	if res, wait := r.waitForInfraProviderID(ctx, log, machine, currentProviderID); wait {
		return res, nil
	}

	// If Machine has a bootstrap dataSecretName that differs from status, align to Machine to avoid duplicates.
	if machine != nil && machine.Spec.Bootstrap.DataSecretName != nil && *machine.Spec.Bootstrap.DataSecretName != "" &&
		kairosConfig.Status.DataSecretName != nil && *kairosConfig.Status.DataSecretName != "" &&
		*machine.Spec.Bootstrap.DataSecretName != *kairosConfig.Status.DataSecretName {
		oldSecretName := *kairosConfig.Status.DataSecretName
		newSecretName := *machine.Spec.Bootstrap.DataSecretName
		log.Info("Bootstrap secret name mismatch; aligning to Machine",
			"oldSecret", oldSecretName,
			"newSecret", newSecretName,
			"machine", machine.Name)

		oldSecret := &corev1.Secret{}
		oldKey := types.NamespacedName{Name: oldSecretName, Namespace: kairosConfig.Namespace}
		if err := r.Get(ctx, oldKey, oldSecret); err == nil {
			_ = r.Delete(ctx, oldSecret)
		}
		oldUserdata := &corev1.Secret{}
		oldUserdataKey := types.NamespacedName{Name: fmt.Sprintf("%s-userdata", oldSecretName), Namespace: kairosConfig.Namespace}
		if err := r.Get(ctx, oldUserdataKey, oldUserdata); err == nil {
			_ = r.Delete(ctx, oldUserdata)
		}

		kairosConfig.Status.DataSecretName = nil
	}

	// If dataSecretName is already set, verify the secret exists and check if regeneration is needed
	if kairosConfig.Status.DataSecretName != nil {
		secret := &corev1.Secret{}
		secretKey := types.NamespacedName{
			Name:      *kairosConfig.Status.DataSecretName,
			Namespace: kairosConfig.Namespace,
		}
		if err := r.Get(ctx, secretKey, secret); err != nil {
			if apierrors.IsNotFound(err) {
				// Secret was deleted, regenerate
				log.Info("Bootstrap secret was deleted, regenerating", "secret", *kairosConfig.Status.DataSecretName)
				kairosConfig.Status.DataSecretName = nil
			} else {
				return ctrl.Result{}, fmt.Errorf("failed to get bootstrap secret: %w", err)
			}
		} else {
			// Secret exists, check if we need to regenerate it due to providerID availability.
			// Note: currentProviderID is already zeroed for Metal3 at the top of this function
			// so the regeneration-check below is a no-op for Metal3 machines.
			needsRegeneration := false

			if currentProviderID != "" {
				// Machine has providerID, check if the secret contains it
				secretData, ok := secret.Data["value"]
				if !ok {
					log.Info("Bootstrap secret missing data, regenerating", "secret", *kairosConfig.Status.DataSecretName)
					needsRegeneration = true
				} else {
					// Kubernetes Secrets are stored base64-encoded in etcd, but client-go
					// already decodes them into Secret.Data. Treat it as plain text.
					cloudConfigStr := string(secretData)
					// Check whether the stored render embeds the providerID and the
					// distribution's post-bootstrap marker (render.go). If the Machine
					// has a providerID but the secret lacks either, regenerate.
					hasProviderIDInSecret, hasPostBootstrapService := renderCarriesProviderID(kairosConfig.Spec.Distribution, cloudConfigStr, currentProviderID)
					// Ensure SSH enable stage exists (regression guard for CAPV access).
					//
					// KD-3a: the `hasSSHPassAuth` check that previously looked for
					// `PasswordAuthentication yes` is gone. That injection was
					// deliberately removed in KD-3a; keeping the substring check
					// caused an infinite regeneration loop (the check always fired
					// "missing", controller rewrote the secret every reconcile).
					// The whole substring-based regeneration heuristic is KD-9 —
					// replacing it with a template-version annotation on the
					// Secret is the proper long-term fix.
					hasSSHEnableStage := strings.Contains(cloudConfigStr, "systemctl enable --now sshd") ||
						strings.Contains(cloudConfigStr, "systemctl enable --now ssh")

					if currentProviderID != "" && (!hasProviderIDInSecret || !hasPostBootstrapService) {
						log.Info("Bootstrap secret missing providerID in post-bootstrap service, regenerating to include it",
							"secret", *kairosConfig.Status.DataSecretName,
							"providerID", currentProviderID,
							"hasProviderIDInSecret", hasProviderIDInSecret,
							"hasPostBootstrapService", hasPostBootstrapService)
						needsRegeneration = true
					}
					if !hasSSHEnableStage {
						log.Info("Bootstrap secret missing SSH enable stage, regenerating",
							"secret", *kairosConfig.Status.DataSecretName)
						needsRegeneration = true
					}
				}
			}

			// kubeadm worker bootstrap-token lifecycle (ADR 0010 P1 item 7), outside
			// the render-once short-circuit below: while the Machine has no nodeRef
			// the recorded token is extended in place (the VM already holds it), and
			// once it has one the token is revoked. Reconcile requeues on the token's
			// clock (kubeadmTokenRecheck). A regeneration triggered above, such as the
			// providerID one, reuses the same token in WorkerJoin.
			switch decision, derr := r.reconcileKubeadmWorkerToken(ctx, log, kairosConfig, machine, cluster, secret); {
			case derr != nil:
				var notReady *bootstrapNotReadyError
				if errors.As(derr, &notReady) {
					log.Info("Waiting to reconcile the kubeadm bootstrap token", "reason", notReady.Reason())
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				}
				return ctrl.Result{}, fmt.Errorf("kubeadm bootstrap token reconcile: %w", derr)
			case decision == kubeadmRefreshRegenerate:
				log.Info("No kubeadm bootstrap token to extend; regenerating bootstrap data",
					"secret", *kairosConfig.Status.DataSecretName)
				needsRegeneration = true
			case decision == kubeadmRefreshCapped:
				const msg = "kubeadm bootstrap token refresh cap exceeded: the node has not registered in time, and the token is no longer extended; " +
					"a MachineHealthCheck (nodeStartupTimeout) is expected to replace this Machine"
				log.Info(msg, "secret", *kairosConfig.Status.DataSecretName)
				conditions.MarkFalse(kairosConfig, bootstrapv1beta2.BootstrapReadyCondition,
					bootstrapv1beta2.BootstrapTokenRefreshCapExceededReason, clusterv1.ConditionSeverityWarning, "%s", msg)
				return ctrl.Result{RequeueAfter: kubeadmTokenRefreshCapRequeue}, nil
			}

			if needsRegeneration {
				// Keep the existing secret name and regenerate its contents.
				// The Machine's bootstrap dataSecretName is immutable, so we must not change it.
				log.Info("Bootstrap secret needs regeneration; will update existing secret",
					"secret", *kairosConfig.Status.DataSecretName)
			} else {
				// Secret exists and is up-to-date, verify it's ready
				log.V(4).Info("Bootstrap data already generated and up-to-date", "secret", *kairosConfig.Status.DataSecretName)
				kairosConfig.Status.Ready = true
				// Ensure initialization.dataSecretCreated is set
				if kairosConfig.Status.Initialization == nil {
					kairosConfig.Status.Initialization = &bootstrapv1beta2.KairosConfigInitialization{}
				}
				kairosConfig.Status.Initialization.DataSecretCreated = true

				if isKubevirtMachine(machine) {
					updated, found, err := r.sanitizeCapkUserdataSecret(ctx, log, kairosConfig, machine)
					if err != nil {
						return ctrl.Result{}, err
					}
					if !found {
						return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
					}
					if updated {
						log.Info("Sanitized CAPK userdata secret", "secret", *kairosConfig.Status.DataSecretName)
					}
				}

				return ctrl.Result{}, nil
			}
		}
	}

	// Generate Kairos cloud-config
	cloudConfig, joinMaterial, err := r.generateCloudConfigM(ctx, log, kairosConfig, machine, cluster)
	if err != nil {
		if errors.Is(err, errLBEndpointNotReady) {
			log.Info("Waiting for control plane LoadBalancer endpoint before generating cloud-config")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		if errors.Is(err, errTokenNotReady) {
			log.Info("Waiting for join token secret before generating cloud-config")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		if errors.Is(err, ErrKubeconfigPushTargetNotReady) {
			// PR-3 resolver gate (ADR 0011): the control plane has not yet
			// pre-created and taken ownership of the staging kubeconfig Secret the
			// node is allowed to PATCH. Requeue rather than hand out a push token
			// with no valid target.
			log.Info("Waiting for the control plane to pre-create the staging kubeconfig Secret before generating cloud-config")
			if kairosConfig.Status.FailureReason == "" {
				conditions.MarkFalse(kairosConfig,
					bootstrapv1beta2.BootstrapReadyCondition,
					bootstrapv1beta2.WaitingForKubeconfigPushTargetReason,
					clusterv1.ConditionSeverityInfo,
					"Waiting for the control plane to pre-create the staging kubeconfig Secret")
			}
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		if errors.Is(err, ErrManagementCAUnavailable) {
			// PR-4 (ADR 0011): the node-push channel is TLS-verified against the
			// management API CA with no insecure fallback, so a control-plane node
			// cannot be handed a push token until a CA is available. The manager
			// normally fails fast at startup; a hit here means the resolver was
			// wired without a CA. Requeue and surface the reason.
			log.Info("Waiting for the management API CA before generating cloud-config (node-push TLS has no insecure fallback)")
			if kairosConfig.Status.FailureReason == "" {
				conditions.MarkFalse(kairosConfig,
					bootstrapv1beta2.BootstrapReadyCondition,
					bootstrapv1beta2.ManagementCAUnavailableReason,
					clusterv1.ConditionSeverityWarning,
					"Waiting for the management API CA to verify the node-push channel")
			}
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		// Typed not-ready signal from a JoinMaterialSource (ADR 0010 P1 item 6):
		// transient workload-cluster connect and API conditions on the kubeadm
		// path. Requeue and leave conditions alone — do NOT park the KairosConfig.
		var notReady *bootstrapNotReadyError
		if errors.As(err, &notReady) {
			log.Info("Waiting on join material before generating cloud-config", "reason", notReady.Reason())
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to generate cloud-config: %w", err)
	}

	// Store the cloud-config as plain text in the secret
	// Kubernetes will automatically base64 encode it when storing in etcd
	// CAPV will read it, base64 decode it (removing Kubernetes encoding), and get plain text
	// CAPV will then pass it to VMware guestinfo properties as userdata (and possibly vendordata)
	// Note: There is a known issue where CAPV may set vendordata without setting guestinfo.vendordata.encoding,
	// which causes Kairos to log "VMWare: Failed to get vendordata: Unknown encoding". However, userdata works
	// correctly, so this error is non-blocking and the cluster will function properly.
	// Do NOT base64 encode it ourselves - let CAPV handle the encoding

	// Create Secret with bootstrap data.
	//
	// Naming (KD-48): the bootstrap Secret is named deterministically after the
	// KairosConfig — which our KCP names identically to the owning Machine
	// (<kcp>-<random suffix>, ADR 0015 PR-4). This mirrors CABPK, where the
	// KubeadmConfig's data Secret is named after the config, and is REQUIRED for
	// correctness with infrastructure providers that derive the userData Secret
	// name from the Machine name rather than from Machine.spec.bootstrap.dataSecretName.
	// CAPM3 (Metal3) is the concrete case: it caches Metal3Machine.status.userData
	// to the Machine name (write-once) during the window before CAPI propagates
	// dataSecretName, then writes that name into BareMetalHost.spec.userData. A
	// random suffix here produced a Secret name CAPM3 never referenced, leaving
	// BMH.userData pointing at a non-existent Secret (provisioning stalled until
	// the Secret was created out-of-band). A stable name == kairosConfig.Name makes
	// the names coincide for every provider and also eliminates the duplicate /
	// orphaned Secrets that a fresh random suffix produced on every regeneration.
	//
	// Precedence still honors an already-set Machine.spec.bootstrap.dataSecretName
	// (immutable once CAPI sets it) so Machines created before this change keep
	// their original (possibly random-suffixed) Secret name across an upgrade.
	secretName := ""
	if machine != nil && machine.Spec.Bootstrap.DataSecretName != nil && *machine.Spec.Bootstrap.DataSecretName != "" {
		secretName = *machine.Spec.Bootstrap.DataSecretName
	} else if kairosConfig.Status.DataSecretName != nil && *kairosConfig.Status.DataSecretName != "" {
		secretName = *kairosConfig.Status.DataSecretName
	} else {
		secretName = kairosConfig.Name
	}

	secretKey := types.NamespacedName{
		Name:      secretName,
		Namespace: kairosConfig.Namespace,
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: kairosConfig.Namespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: cluster.Name,
			},
		},
		Type: clusterv1.ClusterSecretType,
		Data: map[string][]byte{
			"value": []byte(cloudConfig),
		},
	}
	// KD-48a: set the controller owner reference via the scheme instead of
	// hand-rolling it. A KairosConfig fetched with r.Get carries an empty
	// TypeMeta, so the previous hand-rolled reference had empty APIVersion/Kind
	// and the garbage collector could not resolve the owner — the bootstrap
	// Secret (which holds root userdata) was never GC'd when its KairosConfig
	// was deleted. SetControllerReference derives the GVK from the scheme,
	// producing a well-formed, GC-able reference (area CLAUDE.md non-negotiable #3).
	if err := controllerutil.SetControllerReference(kairosConfig, secret, r.Scheme); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set controller reference on bootstrap secret %q: %w", secretName, err)
	}

	// Create or update the secret in-place to preserve the name referenced by Machine
	existingSecret := &corev1.Secret{}
	if err := r.Get(ctx, secretKey, existingSecret); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.Create(ctx, secret); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			return ctrl.Result{}, err
		}
	} else {
		// KD-48b: the bootstrap Secret name is now deterministic, hence
		// predictable. Before overwriting a pre-existing Secret of that name,
		// confirm it is ours — otherwise a Secret pre-seeded by another actor
		// would be silently adopted. (Its content is corrected here, but a node
		// could read it in the window before this runs.) Ownership is proven by
		// an owner reference carrying this KairosConfig's UID, or the cluster-name
		// label this controller always sets (covers Secrets written before KD-48a).
		if !bootstrapSecretBelongsTo(existingSecret, kairosConfig, cluster.Name) {
			return ctrl.Result{}, fmt.Errorf(
				"refusing to overwrite bootstrap secret %q: not owned by KairosConfig %q (foreign Secret with the same name)",
				secretName, kairosConfig.Name)
		}
		existingSecret.Type = secret.Type
		existingSecret.Labels = secret.Labels
		existingSecret.OwnerReferences = secret.OwnerReferences
		existingSecret.Data = secret.Data
		if err := r.Update(ctx, existingSecret); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Update status with dataSecretName
	kairosConfig.Status.DataSecretName = &secretName

	// Persist the NON-SECRET kubeadm bootstrap token ID (ADR 0010 P1 item 8). Every
	// later render reuses this token, and the lifecycle extends and revokes it by
	// this ID. The secret half lives only in the rendered data Secret, never here.
	if joinMaterial.Kubeadm != nil {
		if replaced := joinMaterial.Kubeadm.ReplacedTokenID; replaced != "" {
			log.Info("The recorded kubeadm bootstrap token is gone from the workload cluster; minted a replacement. "+
				"A VM that already booted with the old token cannot join and must be replaced",
				"oldTokenID", replaced, "tokenID", joinMaterial.Kubeadm.TokenID)
		}
		kairosConfig.Status.BootstrapTokenID = joinMaterial.Kubeadm.TokenID
	}

	// Mark secret as Ready - providerID will be included if available, otherwise it will be regenerated later
	// We allow the secret to be Ready even without providerID initially, so VM can be created
	// When providerID becomes available (via VSphereMachine watch), the secret will be regenerated
	if currentProviderID != "" {
		// Verify the freshly-rendered cloud-config embeds the providerID and the
		// distribution's post-bootstrap marker (render.go). cloudConfig is plain
		// text, no need to decode.
		hasProviderIDInSecret, hasPostBootstrapService := renderCarriesProviderID(kairosConfig.Spec.Distribution, cloudConfig, currentProviderID)

		if hasProviderIDInSecret && hasPostBootstrapService {
			kairosConfig.Status.Ready = true
			log.Info("Bootstrap data secret created with providerID", "secret", secretName, "providerID", currentProviderID)
		} else {
			// ProviderID should be included but wasn't - regenerate
			log.Info("Bootstrap secret created but providerID not properly included, will regenerate",
				"secret", secretName,
				"providerID", currentProviderID,
				"hasProviderID", hasProviderIDInSecret,
				"hasPostBootstrapService", hasPostBootstrapService)
			kairosConfig.Status.Ready = false
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	} else {
		// No providerID available yet - mark as Ready so VM can be created
		// When providerID becomes available (via VSphereMachine watch), secret will be regenerated
		kairosConfig.Status.Ready = true
		log.Info("Bootstrap secret created without providerID (will be regenerated when providerID becomes available)",
			"secret", secretName)
	}

	// Set initialization.dataSecretCreated as required by Cluster API contract
	// This field is used by the Machine controller to determine when bootstrap data is ready
	if kairosConfig.Status.Initialization == nil {
		kairosConfig.Status.Initialization = &bootstrapv1beta2.KairosConfigInitialization{}
	}
	kairosConfig.Status.Initialization.DataSecretCreated = true

	if isKubevirtMachine(machine) {
		updated, found, err := r.sanitizeCapkUserdataSecret(ctx, log, kairosConfig, machine)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !found {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		if updated {
			log.Info("Sanitized CAPK userdata secret", "secret", secretName)
		}
	}

	return ctrl.Result{}, nil
}

func isKubevirtMachine(machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}
	return machine.Spec.InfrastructureRef.Kind == "KubevirtMachine" || machine.Spec.InfrastructureRef.Kind == "KubeVirtMachine"
}

// waitForInfraProviderID reports whether to requeue while the infrastructure
// provider finishes publishing a providerID.
//
// It returns (result, true) to requeue, or (zero, false) to proceed. Proceeding
// is the default: the infra machine cannot become Ready until the bootstrap
// secret exists, so blocking on a providerID that only appears after
// provisioning would deadlock.
//
// Metal3 and the Kairos fleet provider are exempt because they deliberately do
// not embed a providerID in the secret at all — CAPM3 owns Node.spec.providerID
// (ADR 0004) and a fleet node self-discovers it (ADR 0008) — so waiting for one
// would never terminate.
func (r *KairosConfigReconciler) waitForInfraProviderID(ctx context.Context, log logr.Logger, machine *clusterv1.Machine, currentProviderID string) (ctrl.Result, bool) {
	if machine == nil || currentProviderID != "" {
		return ctrl.Result{}, false
	}
	if isMetal3Machine(machine) || isFleetMachine(machine) {
		return ctrl.Result{}, false
	}

	infraMachine, err := external.GetObjectFromContractVersionedRef(ctx, r.Client, machine.Spec.InfrastructureRef, machine.Namespace)
	if err != nil {
		// Not yet created, or not readable. Proceed — the secret is a
		// precondition for it existing at all.
		return ctrl.Result{}, false
	}

	if !infraMachineReady(infraMachine) {
		log.V(5).Info("Infrastructure machine not Ready yet, proceeding with bootstrap secret creation",
			"machine", machine.Name,
			"infrastructureKind", machine.Spec.InfrastructureRef.Kind,
			"infrastructureMachine", machine.Spec.InfrastructureRef.Name)
		return ctrl.Result{}, false
	}

	log.V(4).Info("Infrastructure machine is Ready but providerID not yet set, waiting briefly for the provider to set it",
		"machine", machine.Name,
		"infrastructureKind", machine.Spec.InfrastructureRef.Kind,
		"infrastructureMachine", machine.Spec.InfrastructureRef.Name)
	return ctrl.Result{RequeueAfter: 5 * time.Second}, true
}

// infraMachineReady reports readiness from either status.ready or a Ready
// condition. Both are in use across providers, so check both.
func infraMachineReady(infraMachine *unstructured.Unstructured) bool {
	if ready, found, _ := unstructured.NestedBool(infraMachine.Object, "status", "ready"); found && ready {
		return true
	}
	conditions, found, _ := unstructured.NestedSlice(infraMachine.Object, "status", "conditions")
	if !found {
		return false
	}
	for _, cond := range conditions {
		condMap, ok := cond.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := condMap["type"].(string); t == "Ready" {
			if st, _ := condMap["status"].(string); st == "True" {
				return true
			}
		}
	}
	return false
}

// supportsManagementEndpoint returns true for infrastructure kinds whose
// control-plane Machines run the in-node kubeconfig-push block (KD-3b).
//
// Today: KubeVirt (CAPK), vSphere (CAPV), Metal3 (CAPM3), and the Kairos fleet
// provider (KairosFleetMachine). Bare-metal and fleet-claimed nodes have real
// routable IPs and real management-cluster reachability, making the node-push
// pattern a natural fit — the management cluster cannot always dial the workload
// API server directly, so the node pushes its kubeconfig back instead. Fleet is
// treated like CAPM3 here (ADR 0008); without this, a fleet control-plane node
// never publishes its kubeconfig and the KairosControlPlane never reaches
// Initialized.
//
// KD-46 (post-alpha-2): the resolver's RBAC currently grants
// `kubevirt.io/virtualmachineinstances:get` on every cluster that uses this
// gate — including CAPV-only clusters that never read VMI status. The
// over-broad permission is acceptable for alpha-2 (single VM-per-Role, no
// blast-radius expansion) but should be narrowed to per-infrastructure
// Role rules in a follow-up.
func supportsManagementEndpoint(machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}
	// Opt-out, not an allowlist. The rationale above — a node with a routable
	// address pushing its kubeconfig back because the management cluster cannot
	// always dial the workload API server — is a property of the topology, not of
	// any particular infrastructure provider, and it is if anything MORE true for
	// bare-metal providers on isolated provisioning networks.
	//
	// An allowlist silently withheld the push block from every provider not named
	// here, so their control-plane nodes never published a kubeconfig and the
	// KairosControlPlane never reached Initialized — with no error to explain it.
	// Defaulting to enabled is safe because the resolver may return (nil, nil) as
	// a "disabled" signal, which is already handled as "no push block".
	//
	// An absent kind means there is no infrastructure ref to reason about; do not
	// enable the push block on the strength of a blank.
	if machine.Spec.InfrastructureRef.Kind == "" {
		return false
	}

	// List a kind here only if it is known NOT to support the push block.
	switch machine.Spec.InfrastructureRef.Kind {
	case "DockerMachine":
		// CAPD containers share the management cluster's network namespace only
		// incidentally, and the docker provider is a test harness rather than a
		// deployment target; keep its previous behaviour.
		return false
	}
	return true
}

// isMetal3Machine reports whether machine is backed by CAPM3 (Metal3Machine).
// Used as a detection seam for Metal3-specific rendering decisions (Phase 1b).
func isMetal3Machine(machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}
	return machine.Spec.InfrastructureRef.Kind == "Metal3Machine"
}

// isFleetMachine reports whether machine is backed by the Kairos fleet
// infrastructure provider (KairosFleetMachine). Like Metal3, the providerID is not
// known at bootstrap-render time (the node is claimed from an AuroraBoot group after
// the bootstrap data is generated), so the node self-discovers it: the rendered
// cloud-config carries kairos-fleet-discover-provider-id.sh, which derives
// kairos-fleet://<node-id> from the phone-home agent's persisted credentials before
// k3s/k0s starts.
func isFleetMachine(machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}
	return machine.Spec.InfrastructureRef.Kind == "KairosFleetMachine"
}

func (r *KairosConfigReconciler) sanitizeCapkUserdataSecret(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine) (bool, bool, error) {
	secretName := ""
	if machine != nil && machine.Spec.Bootstrap.DataSecretName != nil && *machine.Spec.Bootstrap.DataSecretName != "" {
		secretName = *machine.Spec.Bootstrap.DataSecretName
	} else if kairosConfig.Status.DataSecretName != nil && *kairosConfig.Status.DataSecretName != "" {
		secretName = *kairosConfig.Status.DataSecretName
	}
	if secretName == "" {
		return false, false, nil
	}

	userdataSecretName := fmt.Sprintf("%s-userdata", secretName)
	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Name:      userdataSecretName,
		Namespace: kairosConfig.Namespace,
	}

	if err := r.Get(ctx, secretKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, err
	}

	userdata, ok := secret.Data["userdata"]
	if !ok || len(userdata) == 0 {
		return false, true, nil
	}

	updated, changed := sanitizeCapkUserdata(string(userdata))
	if !changed {
		return false, true, nil
	}

	secret.Data["userdata"] = []byte(updated)
	if err := r.Update(ctx, secret); err != nil {
		if apierrors.IsConflict(err) {
			log.V(4).Info("CAPK userdata secret update conflicted; will retry on next reconcile", "secret", userdataSecretName)
			return false, true, nil
		}
		return false, true, err
	}

	log.V(4).Info("Updated CAPK userdata secret", "secret", userdataSecretName)
	return true, true, nil
}

func sanitizeCapkUserdata(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	updated := make([]string, 0, len(lines))
	currentUser := ""
	inSSHKeys := false
	sshIndent := 0
	changed := false
	expectGroupsList := false
	groupsIndent := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- name:") {
			currentUser = strings.TrimSpace(strings.TrimPrefix(trimmed, "- name:"))
			inSSHKeys = false
			expectGroupsList = false
		}

		if expectGroupsList {
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent > groupsIndent {
				changed = true
				continue
			}
			expectGroupsList = false
		}

		if inSSHKeys {
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent > sshIndent {
				if strings.HasPrefix(strings.TrimSpace(trimmed), "-") {
					keyValue := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
					if strings.HasPrefix(keyValue, "\"") && strings.HasSuffix(keyValue, "\"") {
						keyValue = strings.TrimSuffix(strings.TrimPrefix(keyValue, "\""), "\"")
					}
					if keyValue != "" {
						line = strings.Repeat(" ", indent) + "- \"" + keyValue + "\""
						changed = true
					}
				}
				updated = append(updated, line)
				continue
			}
			inSSHKeys = false
		}

		if currentUser == "capk" {
			if strings.HasPrefix(trimmed, "sudo:") {
				changed = true
				continue
			}
			if strings.HasPrefix(trimmed, "ssh_authorized_keys:") {
				inSSHKeys = true
				sshIndent = len(line) - len(strings.TrimLeft(line, " "))
				updated = append(updated, line)
				continue
			}
			switch trimmed {
			case "groups: users, admin":
				indent := len(line) - len(strings.TrimLeft(line, " "))
				line = strings.Repeat(" ", indent) + "groups: [users, admin]"
				changed = true
			case "groups:":
				groupsIndent = len(line) - len(strings.TrimLeft(line, " "))
				line = strings.Repeat(" ", groupsIndent) + "groups: [users, admin]"
				expectGroupsList = true
				changed = true
			}
		}

		updated = append(updated, line)
	}

	return strings.Join(updated, "\n"), changed
}

// resolveRole returns the effective node role for a KairosConfig: the explicit
// spec.role when set, otherwise inferred from the owning Machine's labels.
// Reconcile needs the role before it renders (to decide whether the
// control-plane endpoint is a precondition), so this lives outside
// generateCloudConfig and both call it.
func resolveRole(kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine) string {
	if role := kairosConfig.Spec.Role; role != "" {
		return role
	}
	if util.IsControlPlaneMachine(machine) {
		return "control-plane"
	}
	return "worker"
}

func (r *KairosConfigReconciler) generateCloudConfig(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine, cluster *clusterv1.Cluster) (string, error) {
	cc, _, err := r.generateCloudConfigM(ctx, log, kairosConfig, machine, cluster)
	return cc, err
}

// kubeadmTokenRefreshCapRequeue is the slow requeue cadence after the kubeadm
// token-refresh hard cap is exceeded (ADR 0010 P1 item 7): keep the condition
// surfaced without extending the token or hammering the workqueue.
const kubeadmTokenRefreshCapRequeue = 10 * time.Minute

// kubeadmRefreshDecision is the outcome of reconcileKubeadmWorkerToken.
type kubeadmRefreshDecision int

const (
	// kubeadmRefreshNone: nothing more to do this pass (not a kubeadm worker, the
	// token was extended, or it was revoked after the node registered).
	kubeadmRefreshNone kubeadmRefreshDecision = iota
	// kubeadmRefreshRegenerate: there is no token left to extend, so re-render the
	// bootstrap data; WorkerJoin mints a replacement.
	kubeadmRefreshRegenerate
	// kubeadmRefreshCapped: the hard cap elapsed; stop extending and surface a condition.
	kubeadmRefreshCapped
)

// kubeadmTokenRefresher returns the kubeadm worker's workerTokenRefresher when
// kairosConfig is a kubeadm worker whose join source implements it, else nil. A
// wiring error (no kubeadm source, N2) is returned as-is.
func (r *KairosConfigReconciler) kubeadmTokenRefresher(kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine) (workerTokenRefresher, error) {
	if bootstrapv1beta2.EffectiveDistribution(kairosConfig.Spec.Distribution) != bootstrapv1beta2.DistributionKubeadm {
		return nil, nil
	}
	if resolveRole(kairosConfig, machine) != "worker" {
		return nil, nil
	}
	src, err := r.joinSourceFor(bootstrapv1beta2.DistributionKubeadm)
	if err != nil {
		return nil, err
	}
	refresher, _ := src.(workerTokenRefresher)
	return refresher, nil
}

// reconcileKubeadmWorkerToken drives a kubeadm worker's bootstrap-token lifecycle
// on the Machine half of CABPK's model (ADR 0010 P1 item 7). It runs on every
// reconcile that finds the bootstrap data Secret already written:
//
//   - nodeRef set: revoke the recorded token and clear its ID. The node has joined.
//   - no nodeRef, past the hard cap: stop extending and report kubeadmRefreshCapped.
//   - no nodeRef: extend the recorded token in place. The VM is holding that token,
//     so it is never replaced while it still exists. A KairosConfig rendered
//     before the ID was recorded gets it back from dataSecret first. Only a token
//     that is gone from the workload cluster yields kubeadmRefreshRegenerate.
//
// It mutates kairosConfig.Status.BootstrapTokenID only (recovery and revoke); the
// deferred patch helper persists it. It never logs the token, only its ID.
func (r *KairosConfigReconciler) reconcileKubeadmWorkerToken(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine, cluster *clusterv1.Cluster, dataSecret *corev1.Secret) (kubeadmRefreshDecision, error) {
	if machine == nil {
		return kubeadmRefreshNone, nil
	}
	refresher, err := r.kubeadmTokenRefresher(kairosConfig, machine)
	if err != nil || refresher == nil {
		return kubeadmRefreshNone, err // err is a terminal wiring error (N2)
	}
	req := JoinRequest{Config: kairosConfig, Machine: machine, Cluster: cluster}

	if machine.Status.NodeRef.Name != "" {
		tokenID := kairosConfig.Status.BootstrapTokenID
		if tokenID == "" {
			return kubeadmRefreshNone, nil
		}
		if err := refresher.RevokeWorkerToken(ctx, req, tokenID); err != nil {
			var notReady *bootstrapNotReadyError
			if errors.As(err, &notReady) {
				return kubeadmRefreshNone, err
			}
			// The trust check refused the workload cluster. Do not fail a joined
			// worker over it: nothing extends the token any more, so it lapses on
			// its own within the TTL. Forget it so this is not retried forever.
			log.Info("Could not revoke the kubeadm bootstrap token of a joined worker; it will expire on its own",
				"tokenID", tokenID, "reason", err.Error())
		} else {
			log.Info("Revoked the kubeadm bootstrap token: the Machine has a nodeRef", "tokenID", tokenID)
		}
		kairosConfig.Status.BootstrapTokenID = ""
		return kubeadmRefreshNone, nil
	}

	// Hard cap: stop extending once the Machine has waited too long for a Node.
	if !machine.CreationTimestamp.IsZero() && r.now().Sub(machine.CreationTimestamp.Time) > kubeadmTokenRefreshCap {
		return kubeadmRefreshCapped, nil
	}

	if kairosConfig.Status.BootstrapTokenID == "" {
		// Rendered before the ID was recorded (or the status write was lost): the
		// token the VM may hold is the one in the data Secret, so take its ID from
		// there rather than minting a new one.
		clusterName := ""
		if cluster != nil {
			clusterName = cluster.Name
		}
		if dataSecret != nil && bootstrapSecretBelongsTo(dataSecret, kairosConfig, clusterName) {
			if id := bootstrapTokenIDFromBootstrapData(dataSecret.Data["value"]); id != "" {
				log.Info("Recovered the kubeadm bootstrap token ID from the bootstrap data Secret", "tokenID", id)
				kairosConfig.Status.BootstrapTokenID = id
			}
		}
		if kairosConfig.Status.BootstrapTokenID == "" {
			return kubeadmRefreshRegenerate, nil
		}
	}

	found, err := refresher.ExtendWorkerToken(ctx, req, kairosConfig.Status.BootstrapTokenID)
	if err != nil {
		return kubeadmRefreshNone, err // bootstrapNotReadyError (transient) or terminal
	}
	if !found {
		log.Info("The kubeadm bootstrap token is gone from the workload cluster; re-rendering to mint a replacement",
			"tokenID", kairosConfig.Status.BootstrapTokenID)
		return kubeadmRefreshRegenerate, nil
	}
	log.V(4).Info("Extended the kubeadm bootstrap token", "tokenID", kairosConfig.Status.BootstrapTokenID)
	return kubeadmRefreshNone, nil
}

// kubeadmTokenRecheck returns how long until the kubeadm worker token lifecycle
// must run again, or 0 when it need not. A Machine with no nodeRef needs its token
// extended on the token's clock, not whenever an unrelated event wakes this
// KairosConfig; a joined Machine still holding a recorded ID needs it revoked.
func (r *KairosConfigReconciler) kubeadmTokenRecheck(kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine) time.Duration {
	if machine == nil {
		return 0
	}
	refresher, err := r.kubeadmTokenRefresher(kairosConfig, machine)
	if err != nil || refresher == nil {
		return 0
	}
	if machine.Status.NodeRef.Name == "" || kairosConfig.Status.BootstrapTokenID != "" {
		return refresher.TokenRecheckInterval()
	}
	return 0
}

// revokeKubeadmTokenOnDelete revokes a deleted kubeadm worker's recorded bootstrap
// token. It is best-effort: deletion is never blocked on the workload cluster
// (which may be going away with the Cluster). A token that cannot be revoked is no
// longer extended by anyone, so it lapses within the TTL.
func (r *KairosConfigReconciler) revokeKubeadmTokenOnDelete(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig) {
	tokenID := kairosConfig.Status.BootstrapTokenID
	if tokenID == "" {
		return
	}
	skip := func(reason string) {
		log.Info("Not revoking the kubeadm bootstrap token on delete; it will expire on its own",
			"tokenID", tokenID, "reason", reason)
	}
	machine, err := util.GetOwnerMachine(ctx, r.Client, kairosConfig.ObjectMeta)
	if err != nil || machine == nil {
		skip("owning Machine not found")
		return
	}
	cluster, err := util.GetClusterFromMetadata(ctx, r.Client, machine.ObjectMeta)
	if err != nil || cluster == nil {
		skip("owning Cluster not found")
		return
	}
	refresher, err := r.kubeadmTokenRefresher(kairosConfig, machine)
	if err != nil || refresher == nil {
		return
	}
	if err := refresher.RevokeWorkerToken(ctx, JoinRequest{Config: kairosConfig, Machine: machine, Cluster: cluster}, tokenID); err != nil {
		skip(err.Error())
		return
	}
	log.Info("Revoked the kubeadm bootstrap token of a deleted KairosConfig", "tokenID", tokenID)
	kairosConfig.Status.BootstrapTokenID = ""
}

// kubeadmJoinConfigPath is where the kubeadm template writes the JoinConfiguration
// (internal/bootstrap/templates/kubeadm_kairos_cloud_config.yaml.tmpl).
const kubeadmJoinConfigPath = "/etc/kubernetes/kairos-kubeadm-join.yaml"

// bootstrapTokenIDFromBootstrapData returns the non-secret ID of the bootstrap
// token in rendered kubeadm bootstrap data, or "" when there is none. It parses
// the cloud-config's write_files entry for the JoinConfiguration and reads
// discovery.bootstrapToken.token; only the ID half leaves this function.
func bootstrapTokenIDFromBootstrapData(data []byte) string {
	var cc struct {
		WriteFiles []struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		} `json:"write_files"`
	}
	if err := yaml.Unmarshal(data, &cc); err != nil {
		return ""
	}
	for _, f := range cc.WriteFiles {
		if f.Path != kubeadmJoinConfigPath {
			continue
		}
		var jc struct {
			Discovery struct {
				BootstrapToken struct {
					Token string `json:"token"`
				} `json:"bootstrapToken"`
			} `json:"discovery"`
		}
		if err := yaml.Unmarshal([]byte(f.Content), &jc); err != nil {
			return ""
		}
		subs := bootstraputil.BootstrapTokenRegexp.FindStringSubmatch(jc.Discovery.BootstrapToken.Token)
		if len(subs) != 3 {
			return ""
		}
		return subs[1]
	}
	return ""
}

// now returns the current time, overridable in tests via r.Now.
func (r *KairosConfigReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// generateCloudConfigM is generateCloudConfig plus the resolved WorkerJoinMaterial,
// so reconcileBootstrapData can persist the non-secret kubeadm token ID to status
// (ADR 0010 P1 item 8). generateCloudConfig is the thin (string, error) wrapper the
// render/characterization tests use.
func (r *KairosConfigReconciler) generateCloudConfigM(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig, machine *clusterv1.Machine, cluster *clusterv1.Cluster) (string, WorkerJoinMaterial, error) {
	// Determine role
	role := resolveRole(kairosConfig, machine)

	// Determine distribution ("" means the default).
	distribution := bootstrapv1beta2.EffectiveDistribution(kairosConfig.Spec.Distribution)

	// Get cluster information.
	serverAddress := kairosConfig.Spec.ServerAddress
	if serverAddress == "" && cluster.Spec.ControlPlaneEndpoint.IsValid() {
		serverAddress = fmt.Sprintf("https://%s:%d", cluster.Spec.ControlPlaneEndpoint.Host, cluster.Spec.ControlPlaneEndpoint.Port)
	}

	// Render through the merged generator keyed by the distribution table
	// (render.go). An unknown distribution returns "unsupported distribution: %s".
	return r.renderCloudConfigM(ctx, log, distribution, kairosConfig, machine, cluster, role, serverAddress)
}

// applyControlPlaneRenderData wires the HA control-plane fields onto td: the
// init/join/single role, the resolved join token, and the kube-vip VIP block
// (ADR 0005 Phase 3). It is the render-side enforcement of CPR-INV-1: it is a
// NO-OP unless role == "control-plane", so a worker KairosConfig that carries a
// controlPlaneRole/VIP (operator-poisoned or stale) never produces a
// control-plane HA artifact. CPR-INV-2 (empty role ≡ single) is handled by the
// TemplateData helpers in internal/bootstrap.
//
// The join token is resolved from the distribution-appropriate *SecretRef
// (TOKEN-INV: *SecretRef only). A missing token Secret surfaces as
// errTokenNotReady so reconcileBootstrapData requeues — the KCP may not have
// written the k0s controller-join token for this joiner yet. The token is never
// logged.
func (r *KairosConfigReconciler) applyControlPlaneRenderData(ctx context.Context, td *bootstrap.TemplateData, kairosConfig *bootstrapv1beta2.KairosConfig, cluster *clusterv1.Cluster, role string) error {
	if role != "control-plane" {
		return nil // CPR-INV-1: workers never consume ControlPlaneRole/VIP.
	}
	td.ControlPlaneRole = string(kairosConfig.Spec.ControlPlaneRole)

	// VIP is consulted by the renderer only on init/join (RenderKubeVIP gate),
	// but copying it whenever present keeps the conversion in one place.
	if v := kairosConfig.Spec.ControlPlaneVIP; v != nil {
		td.VIP = &bootstrap.VIPConfig{
			Address:   v.Address,
			Interface: v.Interface,
			Mode:      v.Mode,
		}
	}

	distribution := bootstrapv1beta2.EffectiveDistribution(kairosConfig.Spec.Distribution)

	// ADR 0005 §E.1: every HA control-plane node (init AND join) reports its own
	// etcd member health into the per-cluster etcd-status Secret over the
	// node-push channel. The renderer needs the target Secret name to build that
	// reporter block. Not for single-node (no quorum to report) or workers.
	if td.ManagementEndpoint != nil && cluster != nil {
		switch kairosConfig.Spec.ControlPlaneRole {
		case bootstrapv1beta2.ControlPlaneRoleInit, bootstrapv1beta2.ControlPlaneRoleJoin:
			td.ManagementEndpoint.EtcdStatusSecretName = bootstrapv1beta2.EtcdStatusSecretName(cluster.Name)
		}
	}

	// The join token is only meaningful for init/join nodes. single needs none.
	switch kairosConfig.Spec.ControlPlaneRole {
	case bootstrapv1beta2.ControlPlaneRoleInit:
		// k0s init: the init node needs no token, and it no longer mints or
		// pushes one. The KairosControlPlane issues the controller-join token for
		// each joiner through the workload API (ADR 0013).
		if distribution == "k0s" {
			break
		}
		// k3s init carries the controller-generated shared server token (written
		// to the token file for BOTH init and join per BLOCKER-1). The
		// control-plane join stays outside the worker JoinMaterialSource seam
		// (M2): resolve it directly.
		token, err := r.resolveControlPlaneJoinToken(ctx, kairosConfig, cluster)
		if err != nil {
			return err
		}
		td.JoinToken = token
	case bootstrapv1beta2.ControlPlaneRoleJoin:
		token, err := r.resolveControlPlaneJoinToken(ctx, kairosConfig, cluster)
		if err != nil {
			return err
		}
		td.JoinToken = token
	}
	return nil
}

// resolveUserPassword returns the user password for the default user, in
// precedence order: UserPasswordSecretRef > inline UserPassword > "" (empty).
//
// Empty is a valid return value here. The validating webhook requires the
// KairosConfig to set at least one of userPassword/userPasswordSecretRef/
// sshPublicKey/gitHubUser, so an empty password just means the user opted
// for SSH-key-only auth. The cloud-config templates handle that by simply
// not emitting a `passwd:` field for the default user.
//
// KD-3a, v0.1.0-alpha.2: this replaced the previous behaviour of defaulting
// to "kairos" when no password was set.
func (r *KairosConfigReconciler) resolveUserPassword(ctx context.Context, kairosConfig *bootstrapv1beta2.KairosConfig) (string, error) {
	if ref := kairosConfig.Spec.UserPasswordSecretRef; ref != nil && ref.Name != "" {
		secretKey, err := secretRefKey(kairosConfig.Namespace, ref.Namespace, ref.Name)
		if err != nil {
			return "", fmt.Errorf("user password: %w", err)
		}
		secret := &corev1.Secret{}
		if err := r.Get(ctx, secretKey, secret); err != nil {
			return "", fmt.Errorf("get user password secret %s/%s: %w", secretKey.Namespace, secretKey.Name, err)
		}
		key := ref.Key
		if key == "" {
			key = "password"
		}
		data, ok := secret.Data[key]
		if !ok {
			return "", fmt.Errorf("user password secret %s/%s does not contain key %q", secretKey.Namespace, secretKey.Name, key)
		}
		return string(data), nil
	}
	return kairosConfig.Spec.UserPassword, nil
}

func (r *KairosConfigReconciler) getControlPlaneLBEndpoint(ctx context.Context, namespace, name string) (string, error) {
	host, _, err := readControlPlaneLBService(ctx, r.Client, namespace, name)
	return host, err
}

// readControlPlaneLBService returns the first ingress address of the
// control-plane LoadBalancer Service, IP before hostname, and its first
// non-zero port (6443 when it has none). host is "" while the Service does not
// exist or has no ingress yet, which is not an error. getControlPlaneLBEndpoint
// puts this host into api.sans on CAPK control planes, so k0sWorkerTokenServer
// reads it from here too.
//
// Unlike controlPlaneLBEndpoint in the control-plane controller, it does not
// fall back to spec.externalIPs. That is deliberate: this is the reader the
// api.sans render uses, and a worker token must name an address in api.sans.
// Change the two together or not at all.
func readControlPlaneLBService(ctx context.Context, c client.Reader, namespace, name string) (string, int32, error) {
	if namespace == "" || name == "" {
		return "", 0, nil
	}
	service := &corev1.Service{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, service); err != nil {
		if apierrors.IsNotFound(err) {
			return "", 0, nil
		}
		return "", 0, err
	}
	port := int32(6443)
	for _, p := range service.Spec.Ports {
		if p.Port != 0 {
			port = p.Port
			break
		}
	}
	if len(service.Status.LoadBalancer.Ingress) == 0 {
		return "", port, nil
	}
	ingress := service.Status.LoadBalancer.Ingress[0]
	if ingress.IP != "" {
		return ingress.IP, port, nil
	}
	return ingress.Hostname, port, nil
}

// reconcileDelete drains the owned bootstrap Secret before removing the
// finalizer. Stripping the finalizer with the Secret still attached leaks the
// rendered cloud-config (containing user passwords and tokens) until
// Kubernetes garbage collection eventually reaps it -- the failure mode
// motivating KD-4.
//
// Returns (result, skipPatch, err). When skipPatch is true the caller MUST
// NOT run the deferred patch.Helper.Patch -- this happens when we just
// issued a bare r.Update for the terminal finalizer-remove step. Once the
// last finalizer drops, the apiserver is free to garbage-collect the
// object, and a follow-up patch from the deferred closure would race that
// GC and surface as a 404.
func (r *KairosConfigReconciler) reconcileDelete(ctx context.Context, log logr.Logger, kairosConfig *bootstrapv1beta2.KairosConfig) (result ctrl.Result, skipPatch bool, err error) {
	// Revoke a kubeadm worker's bootstrap token, best-effort, before the data
	// Secret that carries it goes.
	r.revokeKubeadmTokenOnDelete(ctx, log, kairosConfig)

	gone, err := deleteBootstrapSecret(ctx, r.Client, kairosConfig)
	if err != nil {
		log.Error(err, "Failed to delete bootstrap Secret",
			"kairosConfig", kairosConfig.Name,
			"namespace", kairosConfig.Namespace,
			"uid", kairosConfig.UID)
		return ctrl.Result{}, false, err
	}
	if !gone {
		log.Info("Waiting for bootstrap Secret to be reaped before removing KairosConfig finalizer",
			"kairosConfig", kairosConfig.Name,
			"namespace", kairosConfig.Namespace,
			"secret", *kairosConfig.Status.DataSecretName)
		return ctrl.Result{RequeueAfter: bootstrapDeleteRequeueAfter}, false, nil
	}

	// Terminal step: remove the finalizer with a bare r.Update. The patch
	// helper is bypassed via skipPatch=true so the deferred closure in
	// Reconcile does not race the apiserver's garbage-collection of this
	// object. (KD-4, per maintainer-confirmed plan.)
	controllerutil.RemoveFinalizer(kairosConfig, bootstrapv1beta2.KairosConfigFinalizer)
	if err := r.Update(ctx, kairosConfig); err != nil {
		if apierrors.IsNotFound(err) {
			// Object already gone.
			return ctrl.Result{}, true, nil
		}
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, true, nil
}

// bootstrapDeleteRequeueAfter is the polling interval while waiting for the
// owned bootstrap Secret to be garbage-collected. Short because Secret GC
// is normally near-instant; long enough not to hammer the apiserver.
const bootstrapDeleteRequeueAfter = 5 * time.Second

// kubeconfigPushConfig + ensureKubeconfigPushConfig were moved out to
// management_endpoint_resolver.go's kubeVirtTokenResolver implementation as
// part of KD-33. The reconciler now holds an interface-typed
// MgmtEndpointResolver field and routes through it; main.go wires the
// production kubeVirtTokenResolver, tests wire fakes.

func kubeconfigWriterName(clusterName string) string {
	base := "kairos-kubeconfig-writer"
	name := fmt.Sprintf("%s-%s", base, clusterName)
	if len(name) <= 63 {
		return name
	}
	hash := sha1.Sum([]byte(clusterName))
	suffix := hex.EncodeToString(hash[:6])
	maxClusterLen := 63 - len(base) - len(suffix) - 2
	if maxClusterLen < 1 {
		maxClusterLen = 1
	}
	trimmed := clusterName
	if len(trimmed) > maxClusterLen {
		trimmed = trimmed[:maxClusterLen]
	}
	return fmt.Sprintf("%s-%s-%s", base, trimmed, suffix)
}

// SetupWithManager sets up the controller with the Manager.
// optionalInfraWatches lists infrastructure machine CRDs that the controller watches
// when present. Each entry is tried at startup; missing CRDs are silently skipped.
// When an infrastructure machine changes (e.g. providerID is set), the controller
// re-reconciles the owning KairosConfig to regenerate the bootstrap secret.
var optionalInfraWatches = []schema.GroupVersionKind{
	{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Kind: "VSphereMachine"},
	{Group: "infrastructure.cluster.x-k8s.io", Version: "v1alpha1", Kind: "KubevirtMachine"},
	{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta2", Kind: "Metal3Machine"},
}

func (r *KairosConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	log := ctrl.Log.WithName("KairosConfig")

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&bootstrapv1beta2.KairosConfig{}).
		// Userdata Secret watch. OnlyMetadata: the watch exists to re-enqueue a
		// KairosConfig when its userdata Secret changes, and the mapper needs
		// nothing but name, namespace and labels. Without it the manager's cache
		// would hold every Secret in every watched namespace, data included —
		// the <cluster>-kubeconfig of every workload cluster present, Kairos or
		// not. Secret data is still read live, through the uncached client path.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.secretToKairosConfig),
			ctrlbuilder.OnlyMetadata,
		).
		// HA join-token Secret watch (ADR 0005 Phase 3, BLOCKER-2). Label-filtered
		// to the join-token secret-type label so a join KairosConfig is
		// re-reconciled the moment the KCP writes the k0s token it issued for it
		// (ADR 0013), instead of waiting for the requeue backstop. Distinct
		// handler from the userdata Secret watch above. Also metadata-only: the
		// predicate and the mapper read labels only.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.joinTokenSecretToKairosConfig),
			ctrlbuilder.OnlyMetadata,
			ctrlbuilder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetLabels()[bootstrapv1beta2.ControlPlaneJoinTokenSecretTypeLabel] == bootstrapv1beta2.ControlPlaneJoinTokenSecretTypeValue
			})),
		).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.machineToKairosConfig),
		).
		// Cluster watch (bootstrap-ordering fix). Reconcile refuses to render
		// until Cluster.status.initialization.infrastructureProvisioned is true;
		// without this watch a KairosConfig that arrived early would sit in that
		// state until some unrelated event happened to re-enqueue it. The
		// predicate is the same one CABPK uses, and fires on the paused
		// transitions and on infrastructure becoming provisioned — which is the
		// exact pass in which CAPI also publishes spec.controlPlaneEndpoint.
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.clusterToKairosConfigs),
			ctrlbuilder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), log)),
		)

	for _, gvk := range optionalInfraWatches {
		if !r.gvkExists(mgr, gvk) {
			log.V(2).Info("Skipping watch: CRD not installed", "kind", gvk.Kind, "version", gvk.Version)
			continue
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		builder = builder.Watches(obj, handler.EnqueueRequestsFromMapFunc(r.infraMachineToKairosConfig))
	}

	return builder.Complete(r)
}

func (r *KairosConfigReconciler) gvkExists(mgr ctrl.Manager, gvk schema.GroupVersionKind) bool {
	_, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	return err == nil
}

// secretToKairosConfig maps CAPK userdata secrets to their owning KairosConfig
func (r *KairosConfigReconciler) secretToKairosConfig(ctx context.Context, o client.Object) []reconcile.Request {
	// Reads metadata only: the watch that feeds this mapper is OnlyMetadata, so
	// o is a *metav1.PartialObjectMetadata, not a *corev1.Secret.
	if !strings.HasSuffix(o.GetName(), "-userdata") {
		return nil
	}
	if _, ok := o.GetLabels()[clusterv1.ClusterNameLabel]; !ok {
		return nil
	}

	machineList := &clusterv1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	bootstrapSecretName := strings.TrimSuffix(o.GetName(), "-userdata")
	for _, machine := range machineList.Items {
		if machine.Spec.Bootstrap.DataSecretName == nil {
			continue
		}
		if *machine.Spec.Bootstrap.DataSecretName != bootstrapSecretName {
			continue
		}
		if !machine.Spec.Bootstrap.ConfigRef.IsDefined() {
			continue
		}
		if machine.Spec.Bootstrap.ConfigRef.APIGroup != bootstrapv1beta2.GroupVersion.Group {
			continue
		}
		if machine.Spec.Bootstrap.ConfigRef.Kind != "KairosConfig" {
			continue
		}
		return []reconcile.Request{
			{
				NamespacedName: types.NamespacedName{
					Name:      machine.Spec.Bootstrap.ConfigRef.Name,
					Namespace: machine.Namespace,
				},
			},
		}
	}

	return nil
}

// joinTokenSecretToKairosConfig maps the HA control-plane join-token Secret to
// the control-plane KairosConfigs in its cluster that are waiting on the token
// (ADR 0005 Phase 3, BLOCKER-2). It is label-filtered (the join-token
// secret-type label + the cluster-name label), never name-suffix matched
// (KD-15). When the KCP writes the k0s controller-join token it issued into the
// Secret (ADR 0013), this wakes every pending join KairosConfig immediately
// instead of waiting for the 10s requeue.
//
// It enqueues all control-plane KairosConfigs for the cluster (a small set); the
// reconcile itself is idempotent and no-ops for configs whose bootstrap data is
// already generated, so over-enqueueing is harmless.
func (r *KairosConfigReconciler) joinTokenSecretToKairosConfig(ctx context.Context, o client.Object) []reconcile.Request {
	// Reads metadata only: the watch that feeds this mapper is OnlyMetadata, so
	// o is a *metav1.PartialObjectMetadata, not a *corev1.Secret.
	labels := o.GetLabels()
	if labels[bootstrapv1beta2.ControlPlaneJoinTokenSecretTypeLabel] != bootstrapv1beta2.ControlPlaneJoinTokenSecretTypeValue {
		return nil
	}
	clusterName := labels[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		return nil
	}

	kcList := &bootstrapv1beta2.KairosConfigList{}
	if err := r.List(ctx, kcList, client.InNamespace(o.GetNamespace()),
		client.MatchingLabels{clusterv1.ClusterNameLabel: clusterName}); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for i := range kcList.Items {
		kc := &kcList.Items[i]
		if kc.Spec.Role != "control-plane" {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: kc.Name, Namespace: kc.Namespace},
		})
	}
	return requests
}

// machineToKairosConfig maps a Machine to its KairosConfig
func (r *KairosConfigReconciler) machineToKairosConfig(ctx context.Context, o client.Object) []reconcile.Request {
	machine, ok := o.(*clusterv1.Machine)
	if !ok {
		return nil
	}

	// Check if Machine has a bootstrap config reference
	if !machine.Spec.Bootstrap.ConfigRef.IsDefined() {
		return nil
	}

	// Check if it's a KairosConfig
	if machine.Spec.Bootstrap.ConfigRef.APIGroup != bootstrapv1beta2.GroupVersion.Group {
		return nil
	}
	if machine.Spec.Bootstrap.ConfigRef.Kind != "KairosConfig" {
		return nil
	}

	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Name:      machine.Spec.Bootstrap.ConfigRef.Name,
				Namespace: machine.Namespace,
			},
		},
	}
}

// clusterToKairosConfigs maps a Cluster to every KairosConfig owned by one of
// its Machines, so a config parked on the "cluster infrastructure is not ready"
// path is re-reconciled the moment the Cluster becomes provisioned instead of
// waiting for an unrelated event.
//
// It routes through the Machine list rather than listing KairosConfigs by the
// cluster-name label directly: a Machine always carries that label (CAPI
// guarantees it), and Machine.spec.bootstrap.configRef is the same edge
// Reconcile itself walks, so the mapper cannot drift from the set of configs
// this controller actually acts on.
func (r *KairosConfigReconciler) clusterToKairosConfigs(ctx context.Context, o client.Object) []reconcile.Request {
	cluster, ok := o.(*clusterv1.Cluster)
	if !ok {
		return nil
	}

	machineList := &clusterv1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{clusterv1.ClusterNameLabel: cluster.Name}); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for i := range machineList.Items {
		requests = append(requests, r.machineToKairosConfig(ctx, &machineList.Items[i])...)
	}
	return requests
}

// infraMachineToKairosConfig maps any infrastructure machine (VSphereMachine, KubevirtMachine, etc.)
// to its owning KairosConfig. This triggers re-reconciliation when the infra machine changes
// (e.g. providerID is set), so the bootstrap secret can be regenerated.
func (r *KairosConfigReconciler) infraMachineToKairosConfig(ctx context.Context, o client.Object) []reconcile.Request {
	if _, ok := o.(*unstructured.Unstructured); !ok {
		return nil
	}
	infraKind := o.GetObjectKind().GroupVersionKind().Kind

	machineList := &clusterv1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, machine := range machineList.Items {
		ref := machine.Spec.InfrastructureRef
		if ref.Kind == infraKind &&
			ref.Name == o.GetName() && machine.Namespace == o.GetNamespace() &&
			machine.Spec.Bootstrap.ConfigRef.IsDefined() &&
			machine.Spec.Bootstrap.ConfigRef.APIGroup == bootstrapv1beta2.GroupVersion.Group &&
			machine.Spec.Bootstrap.ConfigRef.Kind == "KairosConfig" {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      machine.Spec.Bootstrap.ConfigRef.Name,
					Namespace: machine.Namespace,
				},
			})
		}
	}

	return requests
}

// getProviderID retrieves the providerID from the Machine's infrastructure reference
// This is used to configure k0s/kubelet to set the providerID on the Node
// so the Machine controller can match Nodes to Machines
func (r *KairosConfigReconciler) getProviderID(ctx context.Context, log logr.Logger, machine *clusterv1.Machine) string {
	if machine == nil {
		log.V(4).Info("Machine is nil, cannot get providerID")
		return ""
	}

	// First, check if Machine already has providerID set
	if machine.Spec.ProviderID != "" {
		log.Info("Using providerID from Machine spec", "providerID", machine.Spec.ProviderID, "machine", machine.Name)
		return machine.Spec.ProviderID
	}

	// Try to get providerID from infrastructure reference (e.g., VSphereMachine)
	if machine.Spec.InfrastructureRef.Kind == "" {
		log.V(4).Info("Machine has no infrastructure reference, cannot get providerID", "machine", machine.Name)
		return ""
	}

	// For VSphere, get providerID from VSphereMachine spec
	if machine.Spec.InfrastructureRef.Kind == "VSphereMachine" {
		vsphereMachine := &unstructured.Unstructured{}
		vsphereMachine.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "infrastructure.cluster.x-k8s.io",
			Version: "v1beta1",
			Kind:    "VSphereMachine",
		})
		vsphereMachineKey := types.NamespacedName{
			Name:      machine.Spec.InfrastructureRef.Name,
			Namespace: machine.Namespace,
		}

		if err := r.Get(ctx, vsphereMachineKey, vsphereMachine); err != nil {
			log.V(4).Info("Failed to get VSphereMachine for providerID", "machine", machine.Name, "vsphereMachine", vsphereMachineKey.Name, "error", err)
			return ""
		}

		// Try to get providerID from spec.providerID first (most reliable)
		if providerID, found, err := unstructured.NestedString(vsphereMachine.Object, "spec", "providerID"); err == nil && found && providerID != "" {
			log.V(4).Info("Found providerID in VSphereMachine spec", "providerID", providerID, "machine", machine.Name, "vsphereMachine", vsphereMachineKey.Name)
			return providerID
		}

		// Try to get VM UUID from status and construct providerID
		// This is set by CAPV after VM is provisioned
		if vmUUID, found, err := unstructured.NestedString(vsphereMachine.Object, "status", "vmUUID"); err == nil && found && vmUUID != "" {
			providerID := fmt.Sprintf("vsphere://%s", vmUUID)
			log.V(4).Info("Constructed providerID from VSphereMachine VM UUID", "providerID", providerID, "vmUUID", vmUUID, "machine", machine.Name, "vsphereMachine", vsphereMachineKey.Name)
			return providerID
		}

		// Check status.providerID as well (some CAPV versions set this)
		if providerID, found, err := unstructured.NestedString(vsphereMachine.Object, "status", "providerID"); err == nil && found && providerID != "" {
			log.V(4).Info("Found providerID in VSphereMachine status", "providerID", providerID, "machine", machine.Name, "vsphereMachine", vsphereMachineKey.Name)
			return providerID
		}

		log.Info("VSphereMachine found but no providerID or vmUUID available yet", "machine", machine.Name, "vsphereMachine", vsphereMachineKey.Name)
	}

	// For CAPK, get providerID from KubevirtMachine spec
	if machine.Spec.InfrastructureRef.Kind == "KubevirtMachine" || machine.Spec.InfrastructureRef.Kind == "KubeVirtMachine" {
		kubevirtMachine, err := external.GetObjectFromContractVersionedRef(ctx, r.Client, machine.Spec.InfrastructureRef, machine.Namespace)
		if err != nil {
			log.V(4).Info("Failed to get KubevirtMachine for providerID", "machine", machine.Name, "kubevirtMachine", machine.Spec.InfrastructureRef.Name, "error", err)
			return ""
		}

		if providerID, found, err := unstructured.NestedString(kubevirtMachine.Object, "spec", "providerID"); err == nil && found && providerID != "" {
			log.V(4).Info("Found providerID in KubevirtMachine spec", "providerID", providerID, "machine", machine.Name, "kubevirtMachine", machine.Spec.InfrastructureRef.Name)
			return providerID
		}
	}

	// For CAPD, get providerID from DockerMachine spec
	if machine.Spec.InfrastructureRef.Kind == "DockerMachine" {
		dockerMachine, err := external.GetObjectFromContractVersionedRef(ctx, r.Client, machine.Spec.InfrastructureRef, machine.Namespace)
		if err != nil {
			log.V(4).Info("Failed to get DockerMachine for providerID", "machine", machine.Name, "dockerMachine", machine.Spec.InfrastructureRef.Name, "error", err)
			return ""
		}
		if providerID, found, err := unstructured.NestedString(dockerMachine.Object, "spec", "providerID"); err == nil && found && providerID != "" {
			log.V(4).Info("Found providerID in DockerMachine spec", "providerID", providerID, "machine", machine.Name, "dockerMachine", machine.Spec.InfrastructureRef.Name)
			return providerID
		}
	}

	return ""
}

// bootstrapSecretBelongsTo reports whether an existing bootstrap data Secret
// (found under the deterministic name == kairosConfig.Name) belongs to the
// given KairosConfig and may therefore be safely overwritten in place.
//
// KD-48b: with a deterministic, predictable Secret name, the controller must
// not blindly adopt a same-named Secret it did not create. Ownership is proven
// by either:
//   - an owner reference carrying this KairosConfig's UID (the authoritative
//     signal — the UID was set correctly even by the pre-KD-48a hand-rolled
//     reference, so this also covers Secrets written before that fix), or
//   - the cluster-name label this controller always stamps on the Secret.
//
// A Secret matching neither is foreign (operator error or a pre-seed attempt)
// and the caller refuses to overwrite it.
func bootstrapSecretBelongsTo(s *corev1.Secret, kc *bootstrapv1beta2.KairosConfig, clusterName string) bool {
	if kc.UID != "" {
		for _, or := range s.OwnerReferences {
			if or.UID == kc.UID {
				return true
			}
		}
	}
	return clusterName != "" && s.Labels[clusterv1.ClusterNameLabel] == clusterName
}
