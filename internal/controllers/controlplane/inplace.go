/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controlplane

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

const (
	// inPlaceUpdateAnnotation marks the control-plane Machine being updated in
	// place, with the spec.version it is being moved to. It is what keeps the
	// rollout to one machine at a time across reconciles: the update of a single
	// control plane takes the workload API away, so nothing in the workload
	// cluster can record it.
	inPlaceUpdateAnnotation = "controlplane.cluster.x-k8s.io/in-place-update"

	// inPlaceStartedAtAnnotation records (RFC3339) when the in-place update of a
	// Machine started, so an etcd health report from before its reboot is not
	// taken for its return.
	inPlaceStartedAtAnnotation = "controlplane.cluster.x-k8s.io/in-place-update-started-at"

	// osImageUpToDateCondition is the infrastructure machine condition that says
	// it runs the OS image its spec names. Kairos infrastructure providers that
	// support spec.osImage set it.
	osImageUpToDateCondition = "OSImageUpToDate"

	// osImageUpgradeFailedReason is that condition's reason when the upgrade
	// failed, for example because the node came back on its previous image.
	osImageUpgradeFailedReason = "UpgradeFailed"

	// inPlaceRequeueAfter is how often an in-place update is looked at. A node
	// installs its image and reboots, which takes minutes.
	inPlaceRequeueAfter = 20 * time.Second
)

// osImagePath is where an infrastructure machine, and an infrastructure machine
// template's spec.template, hold the Kairos image the machine runs.
var osImagePath = []string{"spec", "osImage"}

func inPlaceStrategy(kcp *controlplanev1beta2.KairosControlPlane) bool {
	return kcp.Spec.RolloutStrategy != nil && kcp.Spec.RolloutStrategy.Type == controlplanev1beta2.InPlaceStrategyType
}

// desiredOSImage returns the osImage of the KCP's current infrastructure machine
// template, or nil when the template names none.
func (r *KairosControlPlaneReconciler) desiredOSImage(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane) (map[string]interface{}, error) {
	tmpl, err := r.machineInfraTemplate(ctx, kcp)
	if err != nil {
		return nil, err
	}
	image, _, err := unstructured.NestedMap(tmpl.Object, append([]string{"spec", "template"}, osImagePath...)...)
	if err != nil {
		return nil, fmt.Errorf("reading %s %s spec.template.spec.osImage: %w", tmpl.GetKind(), tmpl.GetName(), err)
	}
	return image, nil
}

// machineOSImage returns the infrastructure machine of m and the osImage it names.
func (r *KairosControlPlaneReconciler) machineOSImage(ctx context.Context, m *clusterv1.Machine) (*unstructured.Unstructured, map[string]interface{}, error) {
	infra, err := external.GetObjectFromContractVersionedRef(ctx, r.Client, m.Spec.InfrastructureRef, m.Namespace)
	if err != nil {
		return nil, nil, fmt.Errorf("getting the infrastructure machine of %s: %w", m.Name, err)
	}
	image, _, err := unstructured.NestedMap(infra.Object, osImagePath...)
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s %s spec.osImage: %w", infra.GetKind(), infra.GetName(), err)
	}
	return infra, image, nil
}

// outdatedInPlace reports whether m needs an in-place update: it is not on
// spec.version, or its infrastructure machine names another OS image than the
// template does. A template that names no image changes nothing on the machines.
func (r *KairosControlPlaneReconciler) outdatedInPlace(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, m *clusterv1.Machine, desired map[string]interface{}) (bool, error) {
	if !r.machineMatchesVersion(m, kcp.Spec.Version) {
		return true, nil
	}
	if desired == nil {
		return false, nil
	}
	_, image, err := r.machineOSImage(ctx, m)
	if err != nil {
		return false, err
	}
	return !equality.Semantic.DeepEqual(image, desired), nil
}

// reconcileInPlaceRollout updates outdated control-plane machines where they are,
// one at a time. A machine is started only when every other machine is Running
// with a node and, on an HA control plane, taking it down keeps etcd quorum. Its
// Machine gets skip-remediation, since a health check would otherwise delete a
// machine whose reboot outlasts it, and its infrastructure machine gets the
// template's osImage. It is done once the infrastructure reports the image up to
// date, its node is Ready on spec.version, and on HA its etcd member reports
// healthy again; then its Machine moves to spec.version.
func (r *KairosControlPlaneReconciler) reconcileInPlaceRollout(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, plan rolloutPlan, desired map[string]interface{}) (ctrl.Result, error) {
	for _, m := range machines {
		if !m.DeletionTimestamp.IsZero() {
			log.Info("Waiting for a control-plane machine to finish deleting before updating in place", "machine", m.Name)
			return ctrl.Result{RequeueAfter: joinerGateRequeueAfter}, nil
		}
	}

	target := inPlaceTarget(machines, plan.outdated)
	if target.Annotations[inPlaceUpdateAnnotation] == "" {
		return r.startInPlaceUpdate(ctx, log, kcp, cluster, machines, plan, target, desired)
	}
	return r.progressInPlaceUpdate(ctx, log, kcp, cluster, machines, plan, target, desired)
}

// inPlaceTarget is the machine an update already started on, or else the oldest
// outdated machine.
func inPlaceTarget(machines, outdated []*clusterv1.Machine) *clusterv1.Machine {
	for _, m := range machines {
		if m.Annotations[inPlaceUpdateAnnotation] != "" {
			return m
		}
	}
	return outdated[0]
}

func (r *KairosControlPlaneReconciler) startInPlaceUpdate(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, plan rolloutPlan, target *clusterv1.Machine, desired map[string]interface{}) (ctrl.Result, error) {
	// Only a new image moves a Kairos machine to another Kubernetes version.
	if desired == nil {
		conditions.MarkFalse(kcp, controlplanev1beta2.MachinesUpToDateCondition,
			controlplanev1beta2.InPlaceUpdateFailedReason, clusterv1.ConditionSeverityWarning,
			"%s does not run version %s, and the machine template names no osImage to update it in place with",
			target.Name, kcp.Spec.Version)
		return ctrl.Result{}, nil
	}
	for _, m := range machines {
		if m.Name == target.Name {
			continue
		}
		if !m.Status.NodeRef.IsDefined() || m.Status.Phase != string(clusterv1.MachinePhaseRunning) {
			r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("waiting for %s to be Running before updating %s", m.Name, target.Name))
			return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
		}
	}
	// Taking a member down is, for quorum, the same as removing it.
	if ok, reason, err := r.canRemoveMember(ctx, kcp, cluster, target); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to evaluate etcd quorum safety: %w", err)
	} else if !ok {
		log.Info("Holding back an in-place update: etcd quorum would break", "machine", target.Name, "reason", reason)
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("waiting to update %s: %s", target.Name, reason))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}
	if res, proceed := r.identityPreflight(ctx, log, kcp, cluster, "in-place update"); !proceed {
		return res, nil
	}

	// The Machine is marked first: if setting the image fails, the next reconcile
	// finds the update started and sets it again, rather than starting another.
	orig := target.DeepCopy()
	if target.Annotations == nil {
		target.Annotations = map[string]string{}
	}
	target.Annotations[inPlaceUpdateAnnotation] = kcp.Spec.Version
	target.Annotations[inPlaceStartedAtAnnotation] = time.Now().UTC().Format(time.RFC3339)
	target.Annotations[clusterv1.MachineSkipRemediationAnnotation] = ""
	if err := r.Patch(ctx, target, client.MergeFrom(orig)); err != nil {
		return ctrl.Result{}, fmt.Errorf("marking %s for an in-place update: %w", target.Name, err)
	}
	if err := r.setMachineOSImage(ctx, target, desired); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Started an in-place update", "machine", target.Name, "from", target.Spec.Version, "to", kcp.Spec.Version)
	r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place", target.Name))
	return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
}

func (r *KairosControlPlaneReconciler) progressInPlaceUpdate(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, plan rolloutPlan, target *clusterv1.Machine, desired map[string]interface{}) (ctrl.Result, error) {
	// spec.version or the template may have moved on since the update started:
	// the machine is then sent where they are now.
	if err := r.setMachineOSImage(ctx, target, desired); err != nil {
		return ctrl.Result{}, err
	}
	if desired != nil {
		infra, _, err := r.machineOSImage(ctx, target)
		if err != nil {
			return ctrl.Result{}, err
		}
		status, reason, message := infraCondition(infra, osImageUpToDateCondition)
		if reason == osImageUpgradeFailedReason {
			conditions.MarkFalse(kcp, controlplanev1beta2.MachinesUpToDateCondition,
				controlplanev1beta2.InPlaceUpdateFailedReason, clusterv1.ConditionSeverityWarning,
				"%s could not be updated in place: %s", target.Name, message)
			log.Info("In-place update failed", "machine", target.Name, "reason", message)
			return ctrl.Result{}, nil
		}
		if status != string(corev1.ConditionTrue) {
			r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place: %s", target.Name, orWaiting(message)))
			return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
		}
	}

	if ready, why, err := r.nodeOnVersion(ctx, cluster, target, kcp.Spec.Version); err != nil || !ready {
		if err != nil {
			why = err.Error()
		}
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place: %s", target.Name, why))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}
	if plan.desiredReplicas > 1 {
		if healthy, why, err := r.memberHealthySince(ctx, cluster, target); err != nil || !healthy {
			if err != nil {
				why = err.Error()
			}
			r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place: %s", target.Name, why))
			return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
		}
	}

	orig := target.DeepCopy()
	target.Spec.Version = kcp.Spec.Version
	delete(target.Annotations, inPlaceUpdateAnnotation)
	delete(target.Annotations, inPlaceStartedAtAnnotation)
	delete(target.Annotations, clusterv1.MachineSkipRemediationAnnotation)
	if err := r.Patch(ctx, target, client.MergeFrom(orig)); err != nil {
		return ctrl.Result{}, fmt.Errorf("finishing the in-place update of %s: %w", target.Name, err)
	}
	log.Info("Finished an in-place update", "machine", target.Name, "version", kcp.Spec.Version)
	return ctrl.Result{Requeue: true}, nil
}

// setMachineOSImage sets desired as the osImage of m's infrastructure machine. A
// nil desired leaves it alone: the template names no image to move to.
func (r *KairosControlPlaneReconciler) setMachineOSImage(ctx context.Context, m *clusterv1.Machine, desired map[string]interface{}) error {
	if desired == nil {
		return nil
	}
	infra, current, err := r.machineOSImage(ctx, m)
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(current, desired) {
		return nil
	}
	orig := infra.DeepCopy()
	if err := unstructured.SetNestedMap(infra.Object, desired, osImagePath...); err != nil {
		return fmt.Errorf("setting %s %s spec.osImage: %w", infra.GetKind(), infra.GetName(), err)
	}
	if err := r.Patch(ctx, infra, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("setting %s %s spec.osImage: %w", infra.GetKind(), infra.GetName(), err)
	}
	return nil
}

// nodeOnVersion reports whether m's node is Ready with a kubelet on version.
// Versions are compared without their build metadata, which k0s and k3s write
// differently in a release name and in a kubelet.
func (r *KairosControlPlaneReconciler) nodeOnVersion(ctx context.Context, cluster *clusterv1.Cluster, m *clusterv1.Machine, version string) (bool, string, error) {
	if !m.Status.NodeRef.IsDefined() {
		return false, "waiting for its node", nil
	}
	wc, err := r.workloadClientFor(ctx, cluster)
	if err != nil {
		return false, "", fmt.Errorf("reaching the workload cluster: %w", err)
	}
	node := &corev1.Node{}
	if err := wc.Get(ctx, types.NamespacedName{Name: m.Status.NodeRef.Name}, node); err != nil {
		return false, "", fmt.Errorf("getting node %s: %w", m.Status.NodeRef.Name, err)
	}
	if !sameVersion(node.Status.NodeInfo.KubeletVersion, version) {
		return false, fmt.Sprintf("its node runs %s", node.Status.NodeInfo.KubeletVersion), nil
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			return true, "", nil
		}
	}
	return false, "waiting for its node to be Ready", nil
}

// memberHealthySince reports whether m's etcd member reported itself healthy and
// voting after the update started, so a report from before the reboot counts
// for nothing.
func (r *KairosControlPlaneReconciler) memberHealthySince(ctx context.Context, cluster *clusterv1.Cluster, m *clusterv1.Machine) (bool, string, error) {
	status, err := r.readEtcdStatus(ctx, cluster)
	if err != nil {
		return false, "", err
	}
	st, ok := status[m.Status.NodeRef.Name]
	if !ok || !st.Healthy || !st.Voting {
		return false, "waiting for its etcd member to report healthy", nil
	}
	reported, err := time.Parse(time.RFC3339, st.ReportedAt)
	started, startErr := time.Parse(time.RFC3339, m.Annotations[inPlaceStartedAtAnnotation])
	if err != nil || (startErr == nil && !reported.After(started)) {
		return false, "waiting for its etcd member to report since its restart", nil
	}
	return true, "", nil
}

func (r *KairosControlPlaneReconciler) markInPlaceUpdating(kcp *controlplanev1beta2.KairosControlPlane, plan rolloutPlan, detail string) {
	conditions.MarkFalse(kcp, controlplanev1beta2.MachinesUpToDateCondition,
		controlplanev1beta2.InPlaceUpdatingReason, clusterv1.ConditionSeverityInfo,
		"%d control-plane machine(s) to update in place to version %s; %s", len(plan.outdated), kcp.Spec.Version, detail)
}

// infraCondition returns the status, reason and message of an infrastructure
// machine's condition, from metav1 conditions in status.conditions.
func infraCondition(obj *unstructured.Unstructured, condType string) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok || cm["type"] != condType {
			continue
		}
		status, _ = cm["status"].(string)
		reason, _ = cm["reason"].(string)
		message, _ = cm["message"].(string)
		if og, ok := cm["observedGeneration"].(int64); ok && og < obj.GetGeneration() {
			return "", "", "waiting for the infrastructure machine to see its new image"
		}
		return status, reason, message
	}
	return "", "", ""
}

// sameVersion compares two Kubernetes versions on major, minor and patch.
func sameVersion(a, b string) bool {
	va, errA := semver.ParseTolerant(a)
	vb, errB := semver.ParseTolerant(b)
	if errA != nil || errB != nil {
		return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
	}
	return va.Major == vb.Major && va.Minor == vb.Minor && va.Patch == vb.Patch
}

// lowestMachineVersion is the lowest spec.version of the machines, or fallback
// when none has one. While machines are updated in place, the control plane runs
// that version, and status.version must say so: Cluster API holds worker
// upgrades back until the control plane reports the new one.
func lowestMachineVersion(machines []*clusterv1.Machine, fallback string) string {
	lowest, lowestV := "", semver.Version{}
	for _, m := range machines {
		v, err := semver.ParseTolerant(m.Spec.Version)
		if err != nil {
			continue
		}
		if lowest == "" || v.LT(lowestV) {
			lowest, lowestV = m.Spec.Version, v
		}
	}
	if lowest == "" {
		return fallback
	}
	return lowest
}

func orWaiting(message string) string {
	if message == "" {
		return "waiting for its infrastructure to report the new image"
	}
	return message
}
