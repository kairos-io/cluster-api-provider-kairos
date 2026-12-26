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

package v1beta2

// Condition types for KairosControlPlane
const (
	// AvailableCondition indicates that the control plane is available
	AvailableCondition = "Available"

	// KubeconfigReadyCondition indicates whether the workload-cluster
	// kubeconfig Secret has been observed in the management cluster. Under
	// KD-3b the control-plane controller no longer SSHes into nodes to fetch
	// the kubeconfig; instead, the node pushes its kubeconfig via curl using
	// a per-cluster ServiceAccount token and the controller waits for the
	// Secret to appear (watch-driven, no polling).
	//
	// Reasons:
	//   - KubeconfigReadyReason (True) — Secret exists, parses as a valid
	//     kubeconfig, has the expected cluster-name label.
	//   - WaitingForNodePushReason (False) — Secret is not present (or has
	//     no kubeconfig payload). Severity is Info while the elapsed
	//     since-first-observation is under kubeconfigReadyTimeout; escalates
	//     to Warning past that threshold so operators see the stall in the
	//     condition surface.
	KubeconfigReadyCondition = "KubeconfigReady"

	// ControlPlaneJoinedCondition reports HA join progress (ADR 0005 Phase 3).
	// True once readyReplicas == desiredReplicas (all configured CP members have
	// joined and registered a Node). False(Info) with an "n/N joined" message
	// while scaling up. Not surfaced for single-node control planes.
	ControlPlaneJoinedCondition = "ControlPlaneJoined"

	// EtcdHealthyCondition reports control-plane etcd membership health for an HA
	// control plane (ADR 0005 §E.4), derived from the node-reported etcd-status
	// Secret. True when all desired members report healthy + voting; False(Info)
	// when quorum holds but a member is degraded; False(Warning) at or below the
	// (N/2)+1 quorum minimum. Not surfaced for single-node control planes.
	EtcdHealthyCondition = "EtcdHealthy"

	// MachinesUpToDateCondition reports whether every control-plane Machine runs
	// spec.version. True when none is outdated. False(Info, RollingOutReason)
	// while outdated machines are being replaced one at a time; False(Warning,
	// SingleNodeRolloutUnsupportedReason) when a single-node control plane has
	// an outdated machine, which is left unchanged rather than replaced. With the
	// InPlace rollout strategy, False(Info, InPlaceUpdatingReason) while machines
	// are updated in place one at a time, and False(Warning,
	// InPlaceUpdateFailedReason) when one could not be.
	// False(Warning, DistributionMismatchReason or UnsupportedDistributionReason)
	// while control-plane Machines exist and membership changes are held because
	// of the distribution (ADR 0016). updatedReplicas still counts by version
	// only.
	MachinesUpToDateCondition = "MachinesUpToDate"
)

// Condition reasons
const (
	// WaitingForMachinesReason indicates that the control plane is waiting for machines
	WaitingForMachinesReason = "WaitingForMachines"

	// WaitingForVIPOrExternalEndpointReason is a Warning-severity reason on
	// AvailableCondition for an HA control plane (replicas > 1) that has neither
	// a spec.ha.vip block nor an already-populated Cluster control-plane endpoint
	// on non-KubeVirt infrastructure (ADR 0005 Phase 3). Without one of these the
	// HA control plane has no stable, floatable endpoint and joiners cannot reach
	// a durable --server URL. CAPK is exempt (its LoadBalancer Service is the
	// endpoint). External-LB HA is valid: populate the InfraCluster endpoint and
	// this clears without a VIP.
	WaitingForVIPOrExternalEndpointReason = "WaitingForVIPOrExternalEndpoint"

	// ControlPlaneJoiningReason is the False(Info) reason on
	// ControlPlaneJoinedCondition while HA members are still joining.
	ControlPlaneJoiningReason = "ControlPlaneJoining"

	// ControlPlaneJoinedReason is the True reason on ControlPlaneJoinedCondition
	// once all configured HA members have joined.
	ControlPlaneJoinedReason = "ControlPlaneJoined"

	// EtcdHealthyReason is the True reason on EtcdHealthyCondition when all
	// desired etcd members report healthy and voting (ADR 0005 §E.4).
	EtcdHealthyReason = "EtcdHealthy"

	// EtcdQuorumDegradedReason is the False(Info) reason on EtcdHealthyCondition
	// when etcd quorum still holds but fewer than all desired members are
	// healthy+voting.
	EtcdQuorumDegradedReason = "EtcdQuorumDegraded"

	// EtcdQuorumAtRiskReason is the False(Warning) reason on EtcdHealthyCondition
	// when the healthy+voting member count is at or below the (N/2)+1 quorum
	// minimum — one more loss breaks quorum. Also covers the not-yet-formed
	// bring-up window (before members have reported).
	EtcdQuorumAtRiskReason = "EtcdQuorumAtRisk"

	// WorkloadClusterIdentityChangedReason is the False(Error) reason on
	// Ready, EtcdHealthyCondition and AvailableCondition while the control plane is
	// frozen because a workload apiserver answered with a kube-system Namespace
	// UID other than the one pinned on the KairosControlPlane (ADR 0015 PR-2).
	// It means the controller reached a different cluster that shares the CA,
	// for example a member that bootstrapped a new etcd cluster. Control-plane
	// Machine creation and deletion and etcd-leave hook removal stop until an
	// operator re-pins; whole-cluster deletion is not affected.
	WorkloadClusterIdentityChangedReason = "WorkloadClusterIdentityChanged"

	// WaitingForEtcdMemberReason is the False(Info) reason surfaced while the
	// init node has not yet reported a healthy voting etcd member (ADR 0005 §E.1,
	// k0s joiner gate).
	WaitingForEtcdMemberReason = "WaitingForEtcdMember"

	// WaitingForMachinesReadyReason indicates that the control plane is waiting for machines to be ready
	WaitingForMachinesReadyReason = "WaitingForMachinesReady"

	// ControlPlaneInitializationFailedReason indicates that control plane initialization failed
	ControlPlaneInitializationFailedReason = "ControlPlaneInitializationFailed"

	// ControlPlaneInitializationSucceededReason indicates that control plane initialization succeeded
	ControlPlaneInitializationSucceededReason = "ControlPlaneInitializationSucceeded"

	// ScalingUpReason indicates that the control plane is scaling up
	ScalingUpReason = "ScalingUp"

	// ScalingDownReason indicates that the control plane is scaling down
	ScalingDownReason = "ScalingDown"

	// RollingOutReason is the False(Info) reason for MachinesUpToDateCondition
	// while outdated control-plane machines are being replaced.
	RollingOutReason = "RollingOut"

	// SingleNodeRolloutUnsupportedReason is the False(Warning) reason for
	// MachinesUpToDateCondition when a single-node control plane has an outdated
	// machine. Replacement is refused: the single machine runs the whole cluster
	// with no etcd membership another node could join, so a new machine would
	// start a separate, empty cluster, and removing the original afterwards would
	// destroy everything the cluster held.
	SingleNodeRolloutUnsupportedReason = "SingleNodeRolloutUnsupported"

	// InPlaceUpdatingReason is the False(Info) reason for MachinesUpToDateCondition
	// while outdated control-plane machines are updated in place, one at a time.
	InPlaceUpdatingReason = "InPlaceUpdating"

	// InPlaceUpdateFailedReason is the False(Warning) reason for
	// MachinesUpToDateCondition when a control-plane machine could not be updated
	// in place: its infrastructure reported the OS image upgrade failed, a
	// progress deadline passed, or the template's osImage version does not
	// change. The rollout stops there, and the remaining machines are left
	// unchanged. The skip-remediation the KCP added is removed.
	InPlaceUpdateFailedReason = "InPlaceUpdateFailed"

	// WaitingForNodePushReason is the False reason for KubeconfigReadyCondition
	// while the workload-cluster kubeconfig Secret has not yet been observed
	// in the management cluster. Severity transitions from Info to Warning
	// once Status.LastNodePushObserved is older than kubeconfigReadyTimeout.
	WaitingForNodePushReason = "WaitingForNodePush"

	// KubeconfigReadyReason is the True reason for KubeconfigReadyCondition
	// once the workload-cluster kubeconfig Secret has been observed and
	// parses successfully.
	KubeconfigReadyReason = "KubeconfigReady"

	// KubeconfigReadyViaSSHFallbackReason is the True reason for
	// KubeconfigReadyCondition when the kubeconfig Secret was supplied
	// by the opt-in SSH fallback path (Spec.SSHFallback.Enabled=true)
	// rather than the node-push path. Operators auditing "how did this
	// cluster get its kubeconfig?" see this in `kubectl describe kcp`.
	KubeconfigReadyViaSSHFallbackReason = "KubeconfigReadyViaSSHFallback"

	// NodePushRejectedReason is the False reason for KubeconfigReadyCondition
	// when a candidate kubeconfig (staged by a node, or already sitting in the
	// contract Secret) is refused by the sanitizer for a reason that does NOT
	// warrant emptying the contract Secret (ADR 0011 step 4/step 7): a
	// structure-only (S1) or credential-shape (S3) violation on otherwise-clean
	// content. The message names the offending rule, never a byte of the
	// kubeconfig. Severity Warning. NodePushRejected on its own does not make
	// SSH fallback eligible (ADR 0011 G23 restricts eligibility to
	// WaitingForNodePush, SSHFallbackFailed and SSHFallbackMisconfigured); it
	// is condition-only and leaves the contract content untouched.
	NodePushRejectedReason = "NodePushRejected"

	// NodePushCAMismatchReason is the False reason for KubeconfigReadyCondition
	// when the certificate authority of a candidate or of the contract Secret
	// does not match the CA fingerprint pinned on the KairosControlPlane
	// annotation (ADR 0011 step 5). A mismatch neutralizes the contract
	// Secret (empty-in-place) and refuses to republish until an operator
	// re-pins via the KCP annotation — an unexpected CA or a split-brain
	// joiner, never a silent CA swap. Severity Warning. Deliberately NOT in the
	// SSH-fallback eligibility set (G23): auto-recovery must not overwrite a CA
	// the operator has not vetted.
	NodePushCAMismatchReason = "NodePushCAMismatch"

	// KubeconfigSecretNotOwnedReason is the False reason for
	// KubeconfigReadyCondition when the contract Secret exists but is neither
	// controlled by this KairosControlPlane nor adoptable under the ADR 0011
	// adoption criteria (a leftover from a deleted same-name cluster, a
	// Secret created before the Cluster, or a mislabeled Secret). The controller does not touch
	// its content; the message asks the operator to delete it. Severity
	// Warning.
	KubeconfigSecretNotOwnedReason = "KubeconfigSecretNotOwned"

	// KubeconfigCertificateExpiredReason is the False reason for
	// KubeconfigReadyCondition when the contract Secret is otherwise clean and
	// canonical but its inline client certificate is outside its validity
	// window (ADR 0011 step 7, KD-62). Expiry is inevitable in normal
	// operation and MUST NOT empty a cluster's kubeconfig, so this is
	// condition-only: the content is left in place. Severity Warning.
	KubeconfigCertificateExpiredReason = "KubeconfigCertificateExpired"

	// SSHFallbackDialingReason is the False reason for
	// KubeconfigReadyCondition while the SSH fallback path is dialing
	// the workload node. Severity Info. Transitions to True (one of
	// the two Ready reasons) on success, or to SSHFallbackFailedReason
	// on hard error.
	SSHFallbackDialingReason = "SSHFallbackDialing"

	// SSHFallbackFailedReason is the False reason for
	// KubeconfigReadyCondition when the SSH fallback attempt failed in
	// a way that prevented kubeconfig retrieval. Severity Warning.
	// Common causes: host-key mismatch, auth failure, file not found
	// on remote. The controller continues to honour any concurrent
	// node-push; a successful node-push will still transition to
	// KubeconfigReadyReason.
	SSHFallbackFailedReason = "SSHFallbackFailed"

	// SSHFallbackMisconfiguredReason is the False reason for
	// KubeconfigReadyCondition when SSHFallback.Enabled=true but a
	// referenced Secret is missing, empty, or unparseable. Severity
	// Warning. Resolution: fix the referenced Secret; the path retries
	// on next reconcile.
	SSHFallbackMisconfiguredReason = "SSHFallbackMisconfigured"

	// WaitingForInfrastructureControlPlaneEndpointReason is the False
	// reason for the KairosControlPlane AvailableCondition and the
	// derived ReadyCondition while `Cluster.Spec.ControlPlaneEndpoint`
	// is not yet populated. Severity Info.
	//
	// Per the CAPI v1beta2 contract, the infrastructure provider's
	// `<Infra>Cluster` resource is the source of truth for the
	// control-plane endpoint:
	//   - CAPV operators set `VSphereCluster.Spec.ControlPlaneEndpoint`.
	//   - CAPK operators set
	//     `KubevirtCluster.Spec.ControlPlaneServiceTemplate`; CAPK then
	//     creates the LoadBalancer Service and reflects its IP into
	//     `KubevirtCluster.Spec.ControlPlaneEndpoint`.
	//   - CAPD operators set `Cluster.Spec.ControlPlaneEndpoint`
	//     directly (CAPD does not auto-discover).
	// CAPI core then copies `<Infra>Cluster.Spec.ControlPlaneEndpoint`
	// into `Cluster.Spec.ControlPlaneEndpoint`. This Reason names that
	// upstream wait so operators see clearly that the control-plane
	// controller is correctly NOT writing the field (KD-12). Closely
	// related to CAPI's own
	// `InfrastructureReadyV1Beta1Condition` /
	// `WaitingForInfrastructureFallback` on the Cluster — when the
	// infrastructure provider is itself stalled, this Reason on KCP
	// and that condition on the Cluster show up together; operators
	// fix the InfraCluster spec and both clear.
	//
	// Resolution: set the endpoint on the InfraCluster per the
	// upstream provider's contract. For an in-flight cluster, also
	// valid to `kubectl edit cluster <name>` and populate
	// `spec.controlPlaneEndpoint.host`/`port` directly — CAPI core
	// does not overwrite a populated value.
	WaitingForInfrastructureControlPlaneEndpointReason = "WaitingForInfrastructureControlPlaneEndpoint"

	// UnsupportedDistributionReason is the False(Warning) reason on the
	// KairosControlPlane ReadyCondition when the effective distribution is one
	// the control-plane provider does not support. The only case today is
	// `kubeadm`: ADR 0010 ships kubeadm as a bootstrap (worker-join)
	// distribution in P1, while a kubeadm KairosControlPlane is deferred to P2,
	// so the KCP enum stays [k0s, k3s]. The validating webhook already refuses
	// an explicit `spec.distribution: kubeadm`; this reason covers a
	// KairosControlPlane that references a KairosConfigTemplate whose
	// distribution is kubeadm, whatever spec.distribution says, and an explicit
	// kubeadm that bypassed the webhook. The controller MUST surface this as a
	// condition rather than persist kubeadm into spec.distribution — the webhook
	// would reject that write on every reconcile, producing an error loop.
	//
	// It holds membership changes like DistributionMismatchReason (ADR 0016).
	// With no control-plane Machines, AvailableCondition is False with this
	// reason too and failureReason/failureMessage are set. With Machines, it is
	// set on MachinesUpToDateCondition instead and Available is left alone.
	//
	// Resolution: point the KairosControlPlane at a k0s or k3s KairosConfigTemplate,
	// or wait for P2's kubeadm control-plane support.
	UnsupportedDistributionReason = "UnsupportedDistribution"

	// DistributionMismatchReason is the False(Warning) reason on ReadyCondition
	// and MachinesUpToDateCondition while control-plane Machines exist and
	// spec.distribution does not match what they run (ADR 0016): their
	// KairosConfigs disagree with each other, none of them can be read, or they
	// agree on a distribution other than spec.distribution. The controller
	// stamps each node's distribution on its KairosConfig when it creates the
	// Machine, and a node never changes distribution, so a changed
	// spec.distribution cannot be acted on.
	//
	// While it is set the controller creates and deletes no control-plane
	// Machine, mints and extends no join token and removes no orphan etcd
	// member. Status, the kubeconfig, metadata propagation and the etcd leave
	// of a Machine an operator deleted carry on, and AvailableCondition is not
	// changed: the control plane still serves.
	//
	// Resolution: set spec.distribution back to what the Machines run, or
	// remove it so the controller writes that value back, on the
	// KairosControlPlane or its KairosControlPlaneTemplate. When the Machines
	// disagree, do the same, then delete the Machines that run the other
	// distribution; the controller never deletes them on its own. Changing a
	// cluster's distribution needs a new Cluster.
	DistributionMismatchReason = "DistributionMismatch"
)
