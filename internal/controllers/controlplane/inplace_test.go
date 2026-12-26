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
	"encoding/json"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

const (
	inPlaceImageOld = "v1.0.0"
	inPlaceImageNew = "v2.0.0"
)

func inPlaceImage(version string) map[string]interface{} {
	return map[string]interface{}{"source": "oci:registry.example/kairos:" + version, "version": version}
}

// inPlaceFixture is a control plane with the InPlace strategy whose template names
// the new image and spec.version, and whose machines run the old ones.
type inPlaceFixture struct {
	g        *WithT
	scheme   *runtime.Scheme
	kcp      *controlplanev1beta2.KairosControlPlane
	cluster  *clusterv1.Cluster
	machines []*clusterv1.Machine
	mgmt     client.Client
	workload client.Client
	r        *KairosControlPlaneReconciler
}

func newInPlaceFixture(g *WithT, replicas int32, templateImage map[string]interface{}, machineVersion string) *inPlaceFixture {
	f := &inPlaceFixture{g: g, scheme: machineMetaScheme(g), cluster: rolloutCluster()}
	g.Expect(apiextensionsv1.AddToScheme(f.scheme)).To(Succeed())
	f.kcp = rolloutKCP(replicas)
	f.kcp.Spec.RolloutStrategy = &controlplanev1beta2.RolloutStrategy{Type: controlplanev1beta2.InPlaceStrategyType}

	tmpl := machineMetaInfraTemplate()
	if templateImage != nil {
		g.Expect(unstructured.SetNestedMap(tmpl.Object, templateImage, "spec", "template", "spec", "osImage")).To(Succeed())
	}
	objs := []client.Object{tmpl, makeInfraCRD("infrastructure.cluster.x-k8s.io", "DockerMachine", "v1beta1")}
	var nodes []client.Object
	for i := range replicas {
		name := []string{"test-kcp-0", "test-kcp-1", "test-kcp-2"}[i]
		m := rolloutMachine(f.kcp, name, machineVersion, time.Duration(3-i)*time.Hour, true)
		m.Spec.InfrastructureRef = clusterv1.ContractVersionedObjectReference{
			APIGroup: "infrastructure.cluster.x-k8s.io", Kind: "DockerMachine", Name: name,
		}
		f.machines = append(f.machines, m)
		objs = append(objs, m, inPlaceInfraMachine(name, inPlaceImage(inPlaceImageOld)))
		nodes = append(nodes, inPlaceNode(m.Status.NodeRef.Name, "v1.30.0+k3s1"))
	}
	if replicas > 1 {
		objs = append(objs, rolloutEtcdStatus(f.cluster, f.machines...))
	}
	f.mgmt = fake.NewClientBuilder().WithScheme(f.scheme).WithObjects(objs...).Build()
	f.workload = workloadWithUID(f.scheme, uidA, nodes...)
	if f.kcp.Annotations == nil {
		f.kcp.Annotations = map[string]string{}
	}
	f.kcp.Annotations[WorkloadClusterUIDAnnotation] = uidA
	f.r = &KairosControlPlaneReconciler{Client: f.mgmt, Scheme: f.scheme, WorkloadClientFactory: staticWorkloadClient(f.workload)}
	if replicas > 1 {
		reports := map[string]time.Time{}
		for _, m := range f.machines {
			reports[m.Status.NodeRef.Name] = time.Now()
		}
		f.etcdReports(reports)
	}
	return f
}

func inPlaceInfraMachine(name string, image map[string]interface{}) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Kind: "DockerMachine"})
	obj.SetName(name)
	obj.SetNamespace("default")
	_ = unstructured.SetNestedMap(obj.Object, image, "spec", "osImage")
	return obj
}

func inPlaceNode(name, kubelet string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: kubelet},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func (f *inPlaceFixture) reconcile() {
	_, err := f.r.reconcileMachinesListed(context.Background(), log.Log, f.kcp, f.cluster)
	f.g.Expect(err).NotTo(HaveOccurred())
}

func (f *inPlaceFixture) machine(name string) *clusterv1.Machine {
	m := &clusterv1.Machine{}
	f.g.Expect(f.mgmt.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, m)).To(Succeed())
	return m
}

func (f *inPlaceFixture) infraMachine(name string) *unstructured.Unstructured {
	obj := inPlaceInfraMachine(name, nil)
	f.g.Expect(f.mgmt.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	return obj
}

// infraReports makes the infrastructure machine report its OSImageUpToDate
// condition for its current generation.
func (f *inPlaceFixture) infraReports(name, status, reason string) {
	obj := f.infraMachine(name)
	f.g.Expect(unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{
		"type": osImageUpToDateCondition, "status": status, "reason": reason, "message": reason,
		"observedGeneration": obj.GetGeneration(), "lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339),
	}}, "status", "conditions")).To(Succeed())
	f.g.Expect(f.mgmt.Update(context.Background(), obj)).To(Succeed())
}

// infraReportsAt is infraReports with the condition's lastTransitionTime.
func (f *inPlaceFixture) infraReportsAt(name, status, reason string, at time.Time) {
	obj := f.infraMachine(name)
	f.g.Expect(unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{
		"type": osImageUpToDateCondition, "status": status, "reason": reason, "message": reason,
		"observedGeneration": obj.GetGeneration(), "lastTransitionTime": at.UTC().Format(time.RFC3339),
	}}, "status", "conditions")).To(Succeed())
	f.g.Expect(f.mgmt.Update(context.Background(), obj)).To(Succeed())
}

// etcdReports replaces the etcd-status Secret's records: every named node
// reports itself a healthy voting member at the given time.
func (f *inPlaceFixture) etcdReports(reports map[string]time.Time) {
	secret := &corev1.Secret{}
	f.g.Expect(f.mgmt.Get(context.Background(), types.NamespacedName{Namespace: f.cluster.Namespace, Name: etcdStatusSecretName(f.cluster.Name)}, secret)).To(Succeed())
	secret.Data = map[string][]byte{}
	for node, at := range reports {
		b, err := json.Marshal(etcdMemberStatus{Name: node, Healthy: true, Voting: true, Members: len(reports), ReportedAt: at.UTC().Format(time.RFC3339)})
		f.g.Expect(err).NotTo(HaveOccurred())
		secret.Data[node] = b
	}
	f.g.Expect(f.mgmt.Update(context.Background(), secret)).To(Succeed())
}

// annotate merges annotations onto a Machine.
func (f *inPlaceFixture) annotate(name string, annotations map[string]string) {
	m := f.machine(name)
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		m.Annotations[k] = v
	}
	f.g.Expect(f.mgmt.Update(context.Background(), m)).To(Succeed())
}

func (f *inPlaceFixture) osImage(name string) map[string]interface{} {
	image, _, _ := unstructured.NestedMap(f.infraMachine(name).Object, "spec", "osImage")
	return image
}

func (f *inPlaceFixture) setTemplateImage(image map[string]interface{}) {
	tmpl := machineMetaInfraTemplate()
	f.g.Expect(f.mgmt.Get(context.Background(), client.ObjectKeyFromObject(tmpl), tmpl)).To(Succeed())
	f.g.Expect(unstructured.SetNestedMap(tmpl.Object, image, "spec", "template", "spec", "osImage")).To(Succeed())
	f.g.Expect(f.mgmt.Update(context.Background(), tmpl)).To(Succeed())
}

func (f *inPlaceFixture) nodeRuns(name, kubelet string) {
	node := &corev1.Node{}
	f.g.Expect(f.workload.Get(context.Background(), types.NamespacedName{Name: name}, node)).To(Succeed())
	node.Status.NodeInfo.KubeletVersion = kubelet
	f.g.Expect(f.workload.Status().Update(context.Background(), node)).To(Succeed())
}

func machineNames(g *WithT, c client.Client) []string {
	names, _ := remainingMachines(g, c)
	return names
}

func TestInPlace_UpdatesTheOnlyControllerWhereItIs(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)

	f.reconcile()

	g.Expect(machineNames(g, f.mgmt)).To(ConsistOf("test-kcp-0"), "an in-place update creates and deletes nothing")
	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).To(HaveKeyWithValue(inPlaceUpdateAnnotation, rolloutNewVersion))
	g.Expect(m.Annotations).To(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(m.Annotations).To(HaveKey(inPlaceSkipRemediationAnnotation))
	image, _, _ := unstructured.NestedMap(f.infraMachine("test-kcp-0").Object, "spec", "osImage")
	g.Expect(image).To(Equal(inPlaceImage(inPlaceImageNew)))
	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdatingReason))
}

func TestInPlace_FinishesOnceTheImageAndTheNodeAreUpToDate(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	// The image is installed, but the node hasn't come back on the new version.
	f.infraReports("test-kcp-0", "True", "UpToDate")
	f.reconcile()
	g.Expect(f.machine("test-kcp-0").Spec.Version).To(Equal(rolloutOldVersion))

	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")
	f.reconcile()
	m := f.machine("test-kcp-0")
	g.Expect(m.Spec.Version).To(Equal(rolloutNewVersion))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceUpdateAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
}

func TestInPlace_WaitsForTheInfrastructureToSeeTheNewImage(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	// A True condition the infrastructure set before it saw the new image counts
	// for nothing.
	obj := f.infraMachine("test-kcp-0")
	g.Expect(unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{
		"type": osImageUpToDateCondition, "status": "True", "reason": "UpToDate",
		"observedGeneration": obj.GetGeneration() - 1, "lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339),
	}}, "status", "conditions")).To(Succeed())
	g.Expect(f.mgmt.Update(context.Background(), obj)).To(Succeed())
	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")
	f.reconcile()

	g.Expect(f.machine("test-kcp-0").Spec.Version).To(Equal(rolloutOldVersion))
}

func TestInPlace_StopsAtAFailedUpgrade(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	f.infraReports("test-kcp-0", "False", osImageUpgradeFailedReason)
	f.reconcile()

	cond := machinesUpToDate(f.kcp)
	g.Expect(cond.Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
	g.Expect(cond.Severity).To(Equal(clusterv1.ConditionSeverityWarning))
	m := f.machine("test-kcp-0")
	g.Expect(m.Spec.Version).To(Equal(rolloutOldVersion))
	// The failure stays visible, and health checking resumes.
	g.Expect(m.Annotations).To(HaveKey(inPlaceUpdateAnnotation))
	g.Expect(m.Annotations).To(HaveKey(inPlaceStartedAtAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceSkipRemediationAnnotation))
}

func TestInPlace_UpdatesOneHAMemberAtATime(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 3, inPlaceImage(inPlaceImageNew), rolloutOldVersion)

	f.reconcile()
	f.reconcile()

	var started []string
	for _, name := range []string{"test-kcp-0", "test-kcp-1", "test-kcp-2"} {
		if f.machine(name).Annotations[inPlaceUpdateAnnotation] != "" {
			started = append(started, name)
		}
	}
	g.Expect(started).To(ConsistOf("test-kcp-0"), "only the oldest member is updated first")
	g.Expect(machineNames(g, f.mgmt)).To(HaveLen(3))
}

func TestInPlace_AnImageChangeAloneUpdatesAMachine(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutNewVersion)

	f.reconcile()

	g.Expect(f.machine("test-kcp-0").Annotations).To(HaveKey(inPlaceUpdateAnnotation))
}

func TestInPlace_SaysSoWhenTheTemplateNamesNoImage(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, nil, rolloutOldVersion)

	f.reconcile()

	g.Expect(f.machine("test-kcp-0").Annotations).NotTo(HaveKey(inPlaceUpdateAnnotation))
	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
}

func TestSameVersion_IgnoresBuildMetadata(t *testing.T) {
	g := NewWithT(t)
	g.Expect(sameVersion("v1.37.4+k0s", "v1.37.4+k0s.0")).To(BeTrue())
	g.Expect(sameVersion("v1.37.3+k0s", "v1.37.4+k0s.0")).To(BeFalse())
}

func TestLowestMachineVersion(t *testing.T) {
	g := NewWithT(t)
	old := &clusterv1.Machine{Spec: clusterv1.MachineSpec{Version: "v1.37.3+k0s.0"}}
	updated := &clusterv1.Machine{Spec: clusterv1.MachineSpec{Version: "v1.37.4+k0s.0"}}
	lowest, ok := lowestMachineVersion([]*clusterv1.Machine{updated, old})
	g.Expect(ok).To(BeTrue())
	g.Expect(lowest).To(Equal("v1.37.3+k0s.0"))
	_, ok = lowestMachineVersion(nil)
	g.Expect(ok).To(BeFalse())
	// A machine whose version cannot be read could be the lowest.
	_, ok = lowestMachineVersion([]*clusterv1.Machine{updated, {}})
	g.Expect(ok).To(BeFalse())
}

func inPlaceMarked(m *clusterv1.Machine) bool {
	return m.Annotations[inPlaceUpdateAnnotation] != ""
}

// A version change with a template whose image the machine already names would
// wait forever for a node that never changes: it is refused, and the machine is
// left untouched.
func TestInPlace_RefusesAVersionChangeWithoutANewImage(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageOld), rolloutOldVersion)

	f.reconcile()

	m := f.machine("test-kcp-0")
	g.Expect(inPlaceMarked(m)).To(BeFalse())
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceStartedAtAnnotation))
	cond := machinesUpToDate(f.kcp)
	g.Expect(cond.Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
	g.Expect(cond.Severity).To(Equal(clusterv1.ConditionSeverityWarning))
	g.Expect(cond.Message).To(ContainSubstring("set a new osImage"))
}

func TestInPlace_AVersionChangeMidUpdateWithTheSameImageFails(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	f.kcp.Spec.Version = "v1.32.0+k3s1"
	f.reconcile()

	cond := machinesUpToDate(f.kcp)
	g.Expect(cond.Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
	g.Expect(cond.Message).To(ContainSubstring("v1.32.0+k3s1"))
	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).To(HaveKeyWithValue(inPlaceUpdateAnnotation, rolloutNewVersion), "the failure stays visible")
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceSkipRemediationAnnotation))
	g.Expect(m.Spec.Version).To(Equal(rolloutOldVersion))
}

func TestInPlace_AVersionChangeMidUpdateWithANewImageRetargets(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	f.kcp.Spec.Version = "v1.32.0+k3s1"
	f.setTemplateImage(inPlaceImage("v3.0.0"))
	f.reconcile()

	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).To(HaveKeyWithValue(inPlaceUpdateAnnotation, "v1.32.0+k3s1"))
	g.Expect(m.Annotations).To(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(f.osImage("test-kcp-0")).To(Equal(inPlaceImage("v3.0.0")))
	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdatingReason))
}

// A restart between marking the machine and setting its image finds the update
// started and sets the image.
func TestInPlace_ResumesAnUpdateWhoseImageWasNotSet(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.annotate("test-kcp-0", map[string]string{
		inPlaceUpdateAnnotation:                    rolloutNewVersion,
		inPlaceStartedAtAnnotation:                 time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		clusterv1.MachineSkipRemediationAnnotation: "",
		inPlaceSkipRemediationAnnotation:           "true",
	})

	f.reconcile()

	g.Expect(f.osImage("test-kcp-0")).To(Equal(inPlaceImage(inPlaceImageNew)))
	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).To(HaveKeyWithValue(inPlaceUpdateAnnotation, rolloutNewVersion))
	g.Expect(m.Annotations).To(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
}

// Switching away from InPlace mid-update starts no replacement while the
// machine reboots, and cleans up once its update settled.
func TestInPlace_SwitchingTheStrategyAwayCleansUpOnceSettled(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 3, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()
	g.Expect(inPlaceMarked(f.machine("test-kcp-0"))).To(BeTrue())

	f.kcp.Spec.RolloutStrategy = &controlplanev1beta2.RolloutStrategy{Type: controlplanev1beta2.RollingUpdateStrategyType}
	f.reconcile()
	g.Expect(machineNames(g, f.mgmt)).To(HaveLen(3), "no replacement while the machine reboots")
	g.Expect(inPlaceMarked(f.machine("test-kcp-0"))).To(BeTrue())
	g.Expect(f.machine("test-kcp-0").Annotations).To(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(machinesUpToDate(f.kcp).Message).To(ContainSubstring("settle"))

	f.infraReports("test-kcp-0", "True", "UpToDate")
	f.reconcile()

	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceUpdateAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceStartedAtAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceSkipRemediationAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
}

func TestInPlace_LeavesAUserSetSkipRemediationAlone(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.annotate("test-kcp-0", map[string]string{clusterv1.MachineSkipRemediationAnnotation: "set by the user"})

	f.reconcile()
	m := f.machine("test-kcp-0")
	g.Expect(inPlaceMarked(m)).To(BeTrue())
	g.Expect(m.Annotations).To(HaveKeyWithValue(clusterv1.MachineSkipRemediationAnnotation, "set by the user"))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceSkipRemediationAnnotation))

	// A failure does not release it either.
	f.infraReports("test-kcp-0", "False", osImageUpgradeFailedReason)
	f.reconcile()
	g.Expect(f.machine("test-kcp-0").Annotations).To(HaveKeyWithValue(clusterv1.MachineSkipRemediationAnnotation, "set by the user"))

	// Nor does finishing.
	f.infraReports("test-kcp-0", "True", "UpToDate")
	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")
	f.reconcile()
	m = f.machine("test-kcp-0")
	g.Expect(m.Spec.Version).To(Equal(rolloutNewVersion))
	g.Expect(inPlaceMarked(m)).To(BeFalse())
	g.Expect(m.Annotations).To(HaveKeyWithValue(clusterv1.MachineSkipRemediationAnnotation, "set by the user"))
}

// Once Cluster API has deleted the infrastructure machine of a Machine being
// deleted, reading it must not fail every reconcile.
func TestInPlace_SkipsAMachineBeingDeleted(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	deleting := rolloutMachine(f.kcp, "test-kcp-9", rolloutNewVersion, 5*time.Hour, true)
	deleting.Spec.InfrastructureRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: "infrastructure.cluster.x-k8s.io", Kind: "DockerMachine", Name: "test-kcp-9",
	}
	deleting.Finalizers = []string{"test.kairos.io/hold"}
	g.Expect(f.mgmt.Create(context.Background(), deleting)).To(Succeed())
	g.Expect(f.mgmt.Delete(context.Background(), deleting)).To(Succeed())

	f.reconcile()

	g.Expect(inPlaceMarked(f.machine("test-kcp-0"))).To(BeFalse(), "the update waits for the deletion to finish")
	g.Expect(inPlaceMarked(f.machine("test-kcp-9"))).To(BeFalse())
}

func TestInPlace_AMissingInfrastructureMachineIsNotOutdated(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutNewVersion)
	g.Expect(f.mgmt.Delete(context.Background(), f.infraMachine("test-kcp-0"))).To(Succeed())

	outdated, err := f.r.outdatedInPlace(context.Background(), f.kcp, f.machine("test-kcp-0"), inPlaceImage(inPlaceImageNew))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(outdated).To(BeFalse())
}

// spec.replicas lowered while machines are outdated must not make three
// members look like one: taking a healthy member down with only two healthy
// voters would break quorum.
func TestInPlace_AScaleChangeKeepsTheQuorumGate(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 3, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.kcp.Spec.Replicas = ptrInt32(1)
	now := time.Now()
	f.etcdReports(map[string]time.Time{"test-kcp-0-node": now, "test-kcp-1-node": now})

	f.reconcile()

	for _, name := range []string{"test-kcp-0", "test-kcp-1", "test-kcp-2"} {
		g.Expect(inPlaceMarked(f.machine(name))).To(BeFalse(), name)
	}
	g.Expect(machinesUpToDate(f.kcp).Message).To(ContainSubstring("quorum"))
}

// Finishing one HA member needs an etcd report from after its reboot; then the
// next member is started.
func TestInPlace_HAWaitsForAFreshEtcdReportThenStartsTheNextMember(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 3, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	nodes := []string{"test-kcp-0-node", "test-kcp-1-node", "test-kcp-2-node"}
	reportAll := func(at time.Time) {
		r := map[string]time.Time{}
		for _, n := range nodes {
			r[n] = at
		}
		f.etcdReports(r)
	}
	reportAll(time.Now())
	f.reconcile()
	g.Expect(inPlaceMarked(f.machine("test-kcp-0"))).To(BeTrue())

	// The update started ten minutes ago and the image was reported installed
	// now; a report from five minutes ago is from before the reboot.
	f.annotate("test-kcp-0", map[string]string{inPlaceStartedAtAnnotation: time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)})
	installed := time.Now()
	f.infraReportsAt("test-kcp-0", "True", "UpToDate", installed)
	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")
	reportAll(installed.Add(-5 * time.Minute))
	f.reconcile()
	g.Expect(f.machine("test-kcp-0").Spec.Version).To(Equal(rolloutOldVersion), "a stale etcd report is not taken")
	g.Expect(machinesUpToDate(f.kcp).Message).To(ContainSubstring("since its restart"))

	reportAll(installed.Add(time.Minute))
	f.reconcile()
	m := f.machine("test-kcp-0")
	g.Expect(m.Spec.Version).To(Equal(rolloutNewVersion))
	g.Expect(inPlaceMarked(m)).To(BeFalse())

	f.reconcile()
	g.Expect(inPlaceMarked(f.machine("test-kcp-1"))).To(BeTrue(), "the next oldest member is started")
	g.Expect(inPlaceMarked(f.machine("test-kcp-2"))).To(BeFalse())
	g.Expect(f.osImage("test-kcp-1")).To(Equal(inPlaceImage(inPlaceImageNew)))
}

func TestInPlace_FailsWhenTheInfrastructureNeverReports(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	f.reconcile()
	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdatingReason), "within the deadline it waits")

	f.annotate("test-kcp-0", map[string]string{
		inPlaceStartedAtAnnotation: time.Now().Add(-inPlaceProgressDeadline - time.Minute).UTC().Format(time.RFC3339),
	})
	f.reconcile()

	cond := machinesUpToDate(f.kcp)
	g.Expect(cond.Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
	g.Expect(cond.Severity).To(Equal(clusterv1.ConditionSeverityWarning))
	g.Expect(cond.Message).To(And(ContainSubstring("test-kcp-0"), ContainSubstring(osImageUpToDateCondition)))
	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).To(HaveKey(inPlaceUpdateAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(inPlaceSkipRemediationAnnotation))
}

// The infrastructure reports UpToDate from the image version alone, so a new
// source under the same version would be reported installed with no reboot.
func TestInPlace_RefusesASourceChangeWithoutANewVersion(t *testing.T) {
	g := NewWithT(t)
	sameVersionNewSource := map[string]interface{}{"source": "oci:registry.example/other:" + inPlaceImageOld, "version": inPlaceImageOld}
	f := newInPlaceFixture(g, 1, sameVersionNewSource, rolloutNewVersion)

	f.reconcile()

	g.Expect(inPlaceMarked(f.machine("test-kcp-0"))).To(BeFalse())
	g.Expect(f.osImage("test-kcp-0")).To(Equal(inPlaceImage(inPlaceImageOld)))
	cond := machinesUpToDate(f.kcp)
	g.Expect(cond.Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
	g.Expect(cond.Message).To(ContainSubstring("new version"))
}

// A condition that last changed before the update started says nothing about
// this update, even when it is observed for the current generation.
func TestInPlace_IgnoresAConditionFromBeforeTheUpdate(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()

	f.infraReportsAt("test-kcp-0", "True", "UpToDate", time.Now().Add(-time.Hour))
	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")
	f.reconcile()

	g.Expect(f.machine("test-kcp-0").Spec.Version).To(Equal(rolloutOldVersion))
	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdatingReason))
}

// A distribution hold returns before the in-place path, but a passed deadline
// is still reported and the skip-remediation the KCP added is still released.
// Nothing is finished while held.
func TestInPlace_ReleasesOnTheDeadlineWhileHeld(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()
	f.annotate("test-kcp-0", map[string]string{
		inPlaceStartedAtAnnotation: time.Now().Add(-inPlaceProgressDeadline - time.Minute).UTC().Format(time.RFC3339),
	})

	machines, err := f.r.getControlPlaneMachines(context.Background(), f.kcp, f.cluster)
	g.Expect(err).NotTo(HaveOccurred())
	guard := heldGuard(controlplanev1beta2.DistributionMismatchReason, true)
	guard.machines = machines
	_, err = f.r.reconcileMachines(context.Background(), log.Log, f.kcp, f.cluster, guard)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))
	m := f.machine("test-kcp-0")
	g.Expect(m.Annotations).To(HaveKey(inPlaceUpdateAnnotation))
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
	g.Expect(m.Spec.Version).To(Equal(rolloutOldVersion))
}

// A failed update is not final: once the node is back on spec.version and the
// infrastructure reports the image installed, the update finishes.
func TestInPlace_FinishesAfterAFailureOnceTheNodeIsBack(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	f.reconcile()
	f.infraReports("test-kcp-0", "False", osImageUpgradeFailedReason)
	f.reconcile()
	g.Expect(machinesUpToDate(f.kcp).Reason).To(Equal(controlplanev1beta2.InPlaceUpdateFailedReason))

	f.infraReports("test-kcp-0", "True", "UpToDate")
	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")
	f.reconcile()

	m := f.machine("test-kcp-0")
	g.Expect(m.Spec.Version).To(Equal(rolloutNewVersion))
	g.Expect(hasInPlaceMarks(m)).To(BeFalse())
}

// During an image-only rollout every machine is on spec.version, but only the
// ones on the template's image, and not being updated, count as updated.
func TestInPlace_UpdatedReplicasCountsTheImage(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 3, inPlaceImage(inPlaceImageNew), rolloutNewVersion)
	g.Expect(f.r.updateStatus(context.Background(), log.Log, f.kcp, f.cluster)).To(Succeed())
	g.Expect(f.kcp.Status.UpdatedReplicas).To(BeZero())
	g.Expect(f.kcp.Status.Version).To(Equal(rolloutNewVersion))

	// One machine on the new image, one being moved to it.
	obj := f.infraMachine("test-kcp-2")
	g.Expect(unstructured.SetNestedMap(obj.Object, inPlaceImage(inPlaceImageNew), "spec", "osImage")).To(Succeed())
	g.Expect(f.mgmt.Update(context.Background(), obj)).To(Succeed())
	f.annotate("test-kcp-0", map[string]string{inPlaceUpdateAnnotation: rolloutNewVersion})
	g.Expect(f.r.updateStatus(context.Background(), log.Log, f.kcp, f.cluster)).To(Succeed())
	g.Expect(f.kcp.Status.UpdatedReplicas).To(Equal(int32(1)))
}

// status.version never reports past a machine whose version cannot be read.
func TestInPlace_StatusVersionKeepsItsValueWhenAVersionIsUnreadable(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageNew), rolloutOldVersion)
	m := f.machine("test-kcp-0")
	m.Spec.Version = ""
	g.Expect(f.mgmt.Update(context.Background(), m)).To(Succeed())
	f.kcp.Status.Version = rolloutOldVersion

	g.Expect(f.r.updateStatus(context.Background(), log.Log, f.kcp, f.cluster)).To(Succeed())

	g.Expect(f.kcp.Status.Version).To(Equal(rolloutOldVersion))
}

// A machine whose node already runs spec.version on the template's image, as
// after an update the KCP stopped following, is moved to spec.version with no
// update.
func TestInPlace_AdoptsANodeAlreadyOnTheVersion(t *testing.T) {
	g := NewWithT(t)
	f := newInPlaceFixture(g, 1, inPlaceImage(inPlaceImageOld), rolloutOldVersion)
	f.infraReports("test-kcp-0", "True", "UpToDate")
	f.nodeRuns("test-kcp-0-node", "v1.31.0+k3s1")

	f.reconcile()

	m := f.machine("test-kcp-0")
	g.Expect(m.Spec.Version).To(Equal(rolloutNewVersion))
	g.Expect(hasInPlaceMarks(m)).To(BeFalse())
	g.Expect(m.Annotations).NotTo(HaveKey(clusterv1.MachineSkipRemediationAnnotation))
}
