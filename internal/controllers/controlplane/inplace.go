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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	// cluster can record it. The version is compared with spec.version on every
	// reconcile, so a version change made during the update is noticed.
	inPlaceUpdateAnnotation = "controlplane.cluster.x-k8s.io/in-place-update"

	// inPlaceStartedAtAnnotation records (RFC3339) when the in-place update of a
	// Machine started, or last moved to another image. It starts the progress
	// deadline, and an etcd health report from before it counts for nothing.
	inPlaceStartedAtAnnotation = "controlplane.cluster.x-k8s.io/in-place-update-started-at"

	// inPlaceSkipRemediationAnnotation records that the KCP, not the user, put
	// cluster.x-k8s.io/skip-remediation on the Machine, so the KCP removes only
	// what it added. A skip-remediation the user set is never touched.
	inPlaceSkipRemediationAnnotation = "controlplane.cluster.x-k8s.io/in-place-update-skip-remediation"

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

	// inPlaceFailedRequeueAfter is how often a failed in-place update is looked
	// at again. The infrastructure machine is not watched, so a recovery it
	// reports is only seen on a requeue.
	inPlaceFailedRequeueAfter = 5 * time.Minute

	// inPlaceProgressDeadline is how long an in-place update may wait for its
	// infrastructure, node or etcd member, counted from the later of the time
	// it started and the time the infrastructure's OSImageUpToDate condition
	// last changed. Past it the update is reported failed.
	inPlaceProgressDeadline = 30 * time.Minute
)

// osImagePath is where an infrastructure machine, and an infrastructure machine
// template's spec.template, hold the Kairos image the machine runs.
var osImagePath = []string{"spec", "osImage"}

func inPlaceStrategy(kcp *controlplanev1beta2.KairosControlPlane) bool {
	return kcp.Spec.RolloutStrategy != nil && kcp.Spec.RolloutStrategy.Type == controlplanev1beta2.InPlaceStrategyType
}

// inPlaceMembers is the number of control-plane members the in-place quorum and
// etcd checks are sized for: the machines that exist, or spec.replicas when that
// is larger. A scale changed during the update must not make an HA control
// plane look like a single node.
func inPlaceMembers(kcp *controlplanev1beta2.KairosControlPlane, machines []*clusterv1.Machine) int32 {
	n := int32(len(machines))
	if kcp.Spec.Replicas != nil && *kcp.Spec.Replicas > n {
		n = *kcp.Spec.Replicas
	}
	return n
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

// machineOSImage returns the infrastructure machine of m and the osImage it
// names. A missing infrastructure machine is returned as a NotFound error.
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
// template does. A template that names no image changes nothing on the machines,
// and a machine whose infrastructure machine is gone is left to Cluster API.
func (r *KairosControlPlaneReconciler) outdatedInPlace(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, m *clusterv1.Machine, desired map[string]interface{}) (bool, error) {
	if !r.machineMatchesVersion(m, kcp.Spec.Version) {
		return true, nil
	}
	if desired == nil {
		return false, nil
	}
	_, image, err := r.machineOSImage(ctx, m)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !equality.Semantic.DeepEqual(image, desired), nil
}

// reconcileInPlaceRollout updates outdated control-plane machines where they are,
// one at a time (ADR 0018). A machine is started only when every other machine is
// Running with a node and, on an HA control plane, the healthy voting members
// other than it still form a majority of the members that exist. Its Machine gets
// skip-remediation, since a health check would otherwise delete a machine whose
// reboot outlasts it, and its infrastructure machine gets the template's osImage.
// It is done once the infrastructure reports the image up to date for the update,
// its node is Ready on spec.version, and on HA its etcd member reports healthy
// again since the reboot; then its Machine moves to spec.version.
//
// A failed update (the infrastructure reports UpgradeFailed, the progress
// deadline passes, or the Kubernetes version cannot change because the image
// version does not) stops the rollout. The Machine keeps its in-place markers, so
// the failure stays visible, but the skip-remediation the KCP added is removed, so
// normal health checking of the Machine resumes. Setting an osImage with a new
// version starts the update of that Machine over.
func (r *KairosControlPlaneReconciler) reconcileInPlaceRollout(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, plan rolloutPlan, desired map[string]interface{}) (ctrl.Result, error) {
	for _, m := range machines {
		if !m.DeletionTimestamp.IsZero() {
			log.Info("Waiting for a control-plane machine to finish deleting before updating in place", "machine", m.Name)
			return ctrl.Result{RequeueAfter: joinerGateRequeueAfter}, nil
		}
	}

	target := inPlaceTarget(machines, plan.outdated)
	if !inPlaceInFlight(target) {
		return r.startInPlaceUpdate(ctx, log, kcp, cluster, machines, plan, target, desired)
	}
	return r.progressInPlaceUpdate(ctx, log, kcp, cluster, machines, plan, target, desired)
}

// inPlaceInFlight reports whether an in-place update was started on m.
func inPlaceInFlight(m *clusterv1.Machine) bool {
	return m.Annotations[inPlaceUpdateAnnotation] != ""
}

// inPlaceTarget is the machine an update already started on, or else the oldest
// outdated machine.
func inPlaceTarget(machines, outdated []*clusterv1.Machine) *clusterv1.Machine {
	for _, m := range machines {
		if inPlaceInFlight(m) {
			return m
		}
	}
	return outdated[0]
}

// imageVersion is the version an osImage names. It is the identity of the image
// (ADR 0018 D2): the infrastructure reports a node up to date when it runs that
// version, whatever the source.
func imageVersion(image map[string]interface{}) string {
	v, _ := image["version"].(string)
	return v
}

// inPlaceTemplateFailure says why the template's osImage (desired) cannot carry
// target, whose infrastructure machine names current, to spec.version, or "".
// A new image version is what an update carries out; a change of source alone,
// or of spec.version alone, is not one the node can carry out.
func inPlaceTemplateFailure(kcp *controlplanev1beta2.KairosControlPlane, target *clusterv1.Machine, desired, current map[string]interface{}) string {
	switch {
	case desired == nil:
		return fmt.Sprintf("%s does not run what the control plane asks for, and the machine template names no osImage to update it in place with", target.Name)
	case imageVersion(desired) == "":
		return fmt.Sprintf("the machine template's osImage names no version, so %s cannot be updated in place", target.Name)
	case imageVersion(desired) != imageVersion(current):
		return ""
	case !equality.Semantic.DeepEqual(desired, current):
		return fmt.Sprintf("the machine template's osImage changed its source but not its version %s: the infrastructure knows an image by its version, so %s would be reported up to date without installing anything; give the new image a new version",
			imageVersion(desired), target.Name)
	case inPlaceInFlight(target) && target.Annotations[inPlaceUpdateAnnotation] != kcp.Spec.Version:
		return fmt.Sprintf("spec.version changed to %s while %s was being updated in place to %s, and the template's osImage version did not change: the image does not change, so the Kubernetes version cannot change; set a new osImage in the machine template that ships version %s",
			kcp.Spec.Version, target.Name, target.Annotations[inPlaceUpdateAnnotation], kcp.Spec.Version)
	}
	return ""
}

func (r *KairosControlPlaneReconciler) startInPlaceUpdate(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, plan rolloutPlan, target *clusterv1.Machine, desired map[string]interface{}) (ctrl.Result, error) {
	infra, current, err := r.machineOSImage(ctx, target)
	if apierrors.IsNotFound(err) {
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("waiting for the infrastructure machine of %s", target.Name))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if msg := inPlaceTemplateFailure(kcp, target, desired, current); msg != "" {
		return r.failInPlaceUpdate(ctx, log, kcp, nil, "%s", msg)
	}
	if imageVersion(current) == imageVersion(desired) && !r.machineMatchesVersion(target, kcp.Spec.Version) {
		// The image the machine already names is the one it would get, so nothing
		// would change and an update would wait forever. Only when its node
		// already runs spec.version on that image (an update the KCP stopped
		// following, for example after the strategy was switched away and back)
		// is the Machine moved to spec.version, with no update.
		onVersion, _, err := r.nodeOnVersion(ctx, cluster, target, kcp.Spec.Version)
		if err != nil || !onVersion || infraCondition(infra, osImageUpToDateCondition).status != string(corev1.ConditionTrue) {
			return r.failInPlaceUpdate(ctx, log, kcp, nil,
				"%s does not run version %s, and its infrastructure machine already names the template's osImage version %s: the image does not change, so the Kubernetes version cannot change; set a new osImage in the machine template that ships version %s",
				target.Name, kcp.Spec.Version, imageVersion(desired), kcp.Spec.Version)
		}
		if res, proceed := r.identityPreflight(ctx, log, kcp, cluster, "in-place update"); !proceed {
			return res, nil
		}
		orig := target.DeepCopy()
		target.Spec.Version = kcp.Spec.Version
		if err := r.Patch(ctx, target, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, fmt.Errorf("moving %s to the version its node runs: %w", target.Name, err)
		}
		log.Info("A control-plane machine already runs spec.version on the template's image", "machine", target.Name, "version", kcp.Spec.Version)
		return ctrl.Result{Requeue: true}, nil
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
	if ok, reason, err := r.inPlaceQuorumSafe(ctx, kcp, cluster, machines, target); err != nil {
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
	if err := r.markInPlaceStarted(ctx, kcp, target); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.setMachineOSImage(ctx, target, desired); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Started an in-place update", "machine", target.Name, "from", target.Spec.Version, "to", kcp.Spec.Version)
	r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place", target.Name))
	return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
}

// markInPlaceStarted records that the in-place update of target to spec.version
// starts now, and adds skip-remediation, with the KCP's own marker, unless the
// Machine already has one.
func (r *KairosControlPlaneReconciler) markInPlaceStarted(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, target *clusterv1.Machine) error {
	orig := target.DeepCopy()
	if target.Annotations == nil {
		target.Annotations = map[string]string{}
	}
	target.Annotations[inPlaceUpdateAnnotation] = kcp.Spec.Version
	target.Annotations[inPlaceStartedAtAnnotation] = time.Now().UTC().Format(time.RFC3339)
	if _, set := target.Annotations[clusterv1.MachineSkipRemediationAnnotation]; !set {
		target.Annotations[clusterv1.MachineSkipRemediationAnnotation] = ""
		target.Annotations[inPlaceSkipRemediationAnnotation] = "true"
	}
	if err := r.Patch(ctx, target, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("marking %s for an in-place update: %w", target.Name, err)
	}
	return nil
}

func (r *KairosControlPlaneReconciler) progressInPlaceUpdate(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, plan rolloutPlan, target *clusterv1.Machine, desired map[string]interface{}) (ctrl.Result, error) {
	infra, current, err := r.machineOSImage(ctx, target)
	if apierrors.IsNotFound(err) {
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place: waiting for its infrastructure machine", target.Name))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if msg := inPlaceTemplateFailure(kcp, target, desired, current); msg != "" {
		return r.failInPlaceUpdate(ctx, log, kcp, target, "%s", msg)
	}

	// The template may have moved on to another image version since the update
	// started, or the restart of the controller came between marking the Machine
	// and setting its image: the update (re)starts on the image named now.
	started, startedErr := time.Parse(time.RFC3339, target.Annotations[inPlaceStartedAtAnnotation])
	if imageVersion(current) != imageVersion(desired) || startedErr != nil {
		if res, proceed := r.identityPreflight(ctx, log, kcp, cluster, "in-place update"); !proceed {
			return res, nil
		}
		if err := r.markInPlaceStarted(ctx, kcp, target); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.setMachineOSImage(ctx, target, desired); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Sent a machine being updated in place to the template's image", "machine", target.Name, "image", imageVersion(desired), "version", kcp.Spec.Version)
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place", target.Name))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}

	p := inPlaceInfraProgress(target, infra, started, time.Now())
	if p.failed != "" {
		return r.failInPlaceUpdate(ctx, log, kcp, target, "%s", p.failed)
	}
	if !p.upToDate {
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place: %s", target.Name, p.waiting))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}

	waitingFor := ""
	ready, why, err := r.nodeOnVersion(ctx, cluster, target, kcp.Spec.Version)
	switch {
	case err != nil:
		waitingFor = err.Error()
	case !ready:
		waitingFor = why
	case inPlaceMembers(kcp, machines) > 1:
		healthy, why, err := r.memberHealthySince(ctx, cluster, target, p.since)
		if err != nil {
			waitingFor = err.Error()
		} else if !healthy {
			waitingFor = why
		}
	}
	if waitingFor != "" {
		if msg := p.notDoneMessage(target, waitingFor, time.Now()); msg != "" {
			return r.failInPlaceUpdate(ctx, log, kcp, target, "%s", msg)
		}
		r.markInPlaceUpdating(kcp, plan, fmt.Sprintf("updating %s in place: %s", target.Name, waitingFor))
		return ctrl.Result{RequeueAfter: inPlaceRequeueAfter}, nil
	}

	orig := target.DeepCopy()
	target.Spec.Version = kcp.Spec.Version
	removeInPlaceMarks(target)
	if err := r.Patch(ctx, target, client.MergeFrom(orig)); err != nil {
		return ctrl.Result{}, fmt.Errorf("finishing the in-place update of %s: %w", target.Name, err)
	}
	log.Info("Finished an in-place update", "machine", target.Name, "version", kcp.Spec.Version)
	return ctrl.Result{Requeue: true}, nil
}

// inPlaceProgress is where an in-place update stands by its infrastructure
// machine alone, read from the management cluster.
type inPlaceProgress struct {
	// upToDate: the infrastructure reports the image installed, for this update.
	upToDate bool
	// failed is set when the update failed or its deadline passed before the
	// image was reported installed.
	failed string
	// waiting says what the update waits for while neither is set.
	waiting string
	// since is when the deadline, and the etcd report freshness, count from: the
	// later of the start and the last change of the trusted condition.
	since time.Time
}

// inPlaceInfraProgress reads target's update from its infrastructure machine.
// The OSImageUpToDate condition is trusted only when it was observed for the
// object's generation and last changed no earlier than the update started
// (ADR 0018 D2); otherwise it is waited for.
func inPlaceInfraProgress(target *clusterv1.Machine, infra *unstructured.Unstructured, started, now time.Time) inPlaceProgress {
	cond := infraCondition(infra, osImageUpToDateCondition)
	trusted := cond.status != "" && !cond.lastTransition.IsZero() && !cond.lastTransition.Before(started)
	p := inPlaceProgress{since: started}
	if trusted && cond.lastTransition.After(started) {
		p.since = cond.lastTransition
	}
	switch {
	case trusted && cond.reason == osImageUpgradeFailedReason:
		p.failed = fmt.Sprintf("%s could not be updated in place: %s", target.Name, cond.message)
		return p
	case trusted && cond.status == string(corev1.ConditionTrue):
		p.upToDate = true
		return p
	case cond.status != "" && !trusted:
		p.waiting = "waiting for its infrastructure to report on this update"
	default:
		p.waiting = orWaiting(cond.message)
	}
	if now.Sub(p.since) > inPlaceProgressDeadline {
		p.failed = fmt.Sprintf("%s could not be updated in place: its infrastructure machine has not reported the %s condition True within %s (%s)",
			target.Name, osImageUpToDateCondition, inPlaceProgressDeadline, p.waiting)
	}
	return p
}

// notDoneMessage is the failure for an update whose image is installed but whose
// node or etcd member is still not back once the deadline has passed, or "".
func (p inPlaceProgress) notDoneMessage(target *clusterv1.Machine, waitingFor string, now time.Time) string {
	if now.Sub(p.since) <= inPlaceProgressDeadline {
		return ""
	}
	return fmt.Sprintf("%s could not be updated in place: not done %s after its infrastructure reported the new image (%s)",
		target.Name, inPlaceProgressDeadline, waitingFor)
}

// inPlaceQuorumSafe reports whether target can be taken down for its reboot
// (ADR 0018 D3.3). The membership is the machines that exist (or spec.replicas,
// when larger), not spec.replicas alone, which is stale during a scale; taking a
// member down does not shrink it, so the healthy voting members other than
// target must form a majority of the full count. A member counts only with a
// healthy, voting report whose time can be read.
//
// The reports are not required to be recent: the node-side reporter runs once
// per boot, so a recency window would refuse every update on a cluster that has
// run longer than the window.
func (r *KairosControlPlaneReconciler) inPlaceQuorumSafe(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, target *clusterv1.Machine) (bool, string, error) {
	members := inPlaceMembers(kcp, machines)
	if members <= 1 {
		return true, "", nil
	}
	status, err := r.readEtcdStatus(ctx, cluster)
	if err != nil {
		return false, "", err
	}
	healthy := 0
	for _, m := range machines {
		if m.Name == target.Name || !m.Status.NodeRef.IsDefined() {
			continue
		}
		st, ok := status[m.Status.NodeRef.Name]
		if !ok || !st.Healthy || !st.Voting {
			continue
		}
		if _, err := time.Parse(time.RFC3339, st.ReportedAt); err != nil {
			continue
		}
		healthy++
	}
	quorum := int(members/2 + 1)
	if healthy < quorum {
		return false, fmt.Sprintf("taking it down would leave %d healthy voting etcd members of %d, below the quorum minimum ((N/2)+1=%d)",
			healthy, members, quorum), nil
	}
	return true, "", nil
}

// failInPlaceUpdate reports an in-place update that cannot go on. When target is
// set, the skip-remediation the KCP added to it is removed, so normal health
// checking resumes, and the in-place markers stay, so the failure stays visible.
// It requeues slowly: the infrastructure machine is not watched.
func (r *KairosControlPlaneReconciler) failInPlaceUpdate(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, target *clusterv1.Machine, format string, args ...interface{}) (ctrl.Result, error) {
	message := fmt.Sprintf(format, args...)
	conditions.MarkFalse(kcp, controlplanev1beta2.MachinesUpToDateCondition,
		controlplanev1beta2.InPlaceUpdateFailedReason, clusterv1.ConditionSeverityWarning, "%s", message)
	log.Info("In-place update failed", "reason", message)
	if target != nil {
		if err := r.releaseInPlaceSkipRemediation(ctx, target); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: inPlaceFailedRequeueAfter}, nil
}

// releaseInPlaceSkipRemediation removes the skip-remediation the KCP added to m,
// and its marker. One the user, or another controller, set is left alone.
func (r *KairosControlPlaneReconciler) releaseInPlaceSkipRemediation(ctx context.Context, m *clusterv1.Machine) error {
	if _, owned := m.Annotations[inPlaceSkipRemediationAnnotation]; !owned {
		return nil
	}
	orig := m.DeepCopy()
	delete(m.Annotations, clusterv1.MachineSkipRemediationAnnotation)
	delete(m.Annotations, inPlaceSkipRemediationAnnotation)
	if err := r.Patch(ctx, m, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("releasing skip-remediation on %s: %w", m.Name, err)
	}
	return nil
}

// removeInPlaceMarks removes the in-place annotations from m, and the
// skip-remediation only when the KCP added it. It reports whether it changed m.
func removeInPlaceMarks(m *clusterv1.Machine) bool {
	changed := false
	for _, key := range []string{inPlaceUpdateAnnotation, inPlaceStartedAtAnnotation} {
		if _, ok := m.Annotations[key]; ok {
			delete(m.Annotations, key)
			changed = true
		}
	}
	if _, owned := m.Annotations[inPlaceSkipRemediationAnnotation]; owned {
		delete(m.Annotations, inPlaceSkipRemediationAnnotation)
		delete(m.Annotations, clusterv1.MachineSkipRemediationAnnotation)
		changed = true
	}
	return changed
}

// settleInPlaceMarks follows the machines an in-place update was started on
// once the strategy is no longer InPlace (ADR 0018 D3.8). A machine whose update
// settled (its infrastructure reports the image installed, the update failed,
// or its deadline passed) has the in-place annotations, and the skip-remediation
// the KCP added, removed. The names of the machines still rebooting are
// returned: no replacement may start while one is. The osImage set on an
// infrastructure machine is left as it is, since the node may already run it.
// Machines being deleted are skipped.
func (r *KairosControlPlaneReconciler) settleInPlaceMarks(ctx context.Context, log logr.Logger, machines []*clusterv1.Machine) ([]string, error) {
	var unsettled []string
	for _, m := range machines {
		if !m.DeletionTimestamp.IsZero() || !hasInPlaceMarks(m) {
			continue
		}
		if inPlaceInFlight(m) {
			infra, _, err := r.machineOSImage(ctx, m)
			switch {
			case apierrors.IsNotFound(err):
				// Nothing left to reboot.
			case err != nil:
				return nil, err
			default:
				if started, err := time.Parse(time.RFC3339, m.Annotations[inPlaceStartedAtAnnotation]); err == nil {
					if p := inPlaceInfraProgress(m, infra, started, time.Now()); !p.upToDate && p.failed == "" {
						unsettled = append(unsettled, m.Name)
						continue
					}
				}
			}
		}
		orig := m.DeepCopy()
		removeInPlaceMarks(m)
		if err := r.Patch(ctx, m, client.MergeFrom(orig)); err != nil {
			return nil, fmt.Errorf("removing the in-place update annotations from %s: %w", m.Name, err)
		}
		log.Info("Removed the annotations of an in-place update that settled", "machine", m.Name)
	}
	return unsettled, nil
}

func hasInPlaceMarks(m *clusterv1.Machine) bool {
	for _, key := range []string{inPlaceUpdateAnnotation, inPlaceStartedAtAnnotation, inPlaceSkipRemediationAnnotation} {
		if _, ok := m.Annotations[key]; ok {
			return true
		}
	}
	return false
}

// releaseHeldInPlace runs when reconcileMachines returned before the in-place
// path, while a distribution hold or an identity freeze is in force or a leave
// is in progress (ADR 0018 D3.9 and D3.10). It starts and finishes nothing. With
// the InPlace strategy it reports a machine whose update failed or whose deadline
// passed and releases the skip-remediation the KCP added to it; otherwise it
// removes the annotations of updates that settled.
func (r *KairosControlPlaneReconciler) releaseHeldInPlace(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, machines []*clusterv1.Machine) error {
	if !inPlaceStrategy(kcp) {
		_, err := r.settleInPlaceMarks(ctx, log, machines)
		return err
	}
	var desired map[string]interface{}
	desiredRead := false
	for _, m := range machines {
		if !m.DeletionTimestamp.IsZero() || !inPlaceInFlight(m) {
			continue
		}
		started, err := time.Parse(time.RFC3339, m.Annotations[inPlaceStartedAtAnnotation])
		if err != nil {
			continue
		}
		infra, current, err := r.machineOSImage(ctx, m)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !desiredRead {
			if desired, err = r.desiredOSImage(ctx, kcp); err != nil {
				return err
			}
			desiredRead = true
		}
		now := time.Now()
		msg := inPlaceTemplateFailure(kcp, m, desired, current)
		if msg == "" && imageVersion(current) == imageVersion(desired) {
			p := inPlaceInfraProgress(m, infra, started, now)
			msg = p.failed
			if msg == "" && p.upToDate {
				msg = p.notDoneMessage(m, "the control plane is held", now)
			}
		}
		if msg == "" {
			if started.Add(inPlaceProgressDeadline).Before(now) && imageVersion(current) != imageVersion(desired) {
				msg = fmt.Sprintf("%s could not be updated in place: not done %s after it started, and the control plane is held", m.Name, inPlaceProgressDeadline)
			}
		}
		if msg != "" {
			if _, err := r.failInPlaceUpdate(ctx, log, kcp, m, "%s", msg); err != nil {
				return err
			}
		}
	}
	return nil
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
// voting after since: the later of the update's start and the time the
// infrastructure reported the new image installed, which is after the reboot. It
// fails closed: a report whose time cannot be read is not taken.
//
// The report time comes from the node's clock and since from the management
// side, and no skew is allowed for. A node clock running behind only delays the
// update until a later report; one running ahead by more than the reboot takes
// could accept a report from before the reboot, which is why the node must also
// be Ready on spec.version before this is asked.
func (r *KairosControlPlaneReconciler) memberHealthySince(ctx context.Context, cluster *clusterv1.Cluster, m *clusterv1.Machine, since time.Time) (bool, string, error) {
	status, err := r.readEtcdStatus(ctx, cluster)
	if err != nil {
		return false, "", err
	}
	st, ok := status[m.Status.NodeRef.Name]
	if !ok || !st.Healthy || !st.Voting {
		return false, "waiting for its etcd member to report healthy", nil
	}
	reported, err := time.Parse(time.RFC3339, st.ReportedAt)
	if err != nil || !reported.After(since) {
		return false, "waiting for its etcd member to report healthy since its restart", nil
	}
	return true, "", nil
}

func (r *KairosControlPlaneReconciler) markInPlaceUpdating(kcp *controlplanev1beta2.KairosControlPlane, plan rolloutPlan, detail string) {
	conditions.MarkFalse(kcp, controlplanev1beta2.MachinesUpToDateCondition,
		controlplanev1beta2.InPlaceUpdatingReason, clusterv1.ConditionSeverityInfo,
		"%d control-plane machine(s) to update in place to version %s; %s", len(plan.outdated), kcp.Spec.Version, detail)
}

// machineCondition is an infrastructure machine condition as the in-place
// update reads it. lastTransition is zero when it is missing or unreadable.
type machineCondition struct {
	status, reason, message string
	lastTransition          time.Time
}

// infraCondition returns an infrastructure machine's condition, from metav1
// conditions in status.conditions. A condition with no observedGeneration, or
// observed for another generation, is returned empty, with a message saying so.
func infraCondition(obj *unstructured.Unstructured, condType string) machineCondition {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]interface{})
		if !ok || cm["type"] != condType {
			continue
		}
		// Trusted only when observed for the object's generation (ADR 0018 D2).
		if og, ok := cm["observedGeneration"].(int64); !ok || og != obj.GetGeneration() {
			return machineCondition{message: "waiting for the infrastructure machine to see its new image"}
		}
		var out machineCondition
		out.status, _ = cm["status"].(string)
		out.reason, _ = cm["reason"].(string)
		out.message, _ = cm["message"].(string)
		if ts, ok := cm["lastTransitionTime"].(string); ok {
			if t, err := time.Parse(time.RFC3339, ts); err == nil {
				out.lastTransition = t
			}
		}
		return out
	}
	return machineCondition{}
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

// lowestMachineVersion is the lowest spec.version of the machines. While
// machines are updated in place, the control plane runs that version, and
// status.version must say so: Cluster API holds worker upgrades back until the
// control plane reports the new one. It reports false when there are no machines
// or any of them has a version that cannot be read: that machine could be the
// lowest, so no version can be reported with confidence.
func lowestMachineVersion(machines []*clusterv1.Machine) (string, bool) {
	lowest, lowestV := "", semver.Version{}
	for _, m := range machines {
		v, err := semver.ParseTolerant(m.Spec.Version)
		if err != nil {
			return "", false
		}
		if lowest == "" || v.LT(lowestV) {
			lowest, lowestV = m.Spec.Version, v
		}
	}
	return lowest, lowest != ""
}

// inPlaceUpToDate reports whether m counts as updated for status.updatedReplicas
// under the InPlace strategy: on spec.version, not being updated, and on the
// template's image. Anything that cannot be read counts as not updated.
func (r *KairosControlPlaneReconciler) inPlaceUpToDate(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, m *clusterv1.Machine, desired map[string]interface{}) bool {
	if inPlaceInFlight(m) {
		return false
	}
	outdated, err := r.outdatedInPlace(ctx, kcp, m, desired)
	return err == nil && !outdated
}

func orWaiting(message string) string {
	if message == "" {
		return "waiting for its infrastructure to report the new image"
	}
	return message
}
