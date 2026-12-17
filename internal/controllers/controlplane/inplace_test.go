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
	g.Expect(f.machine("test-kcp-0").Spec.Version).To(Equal(rolloutOldVersion))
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
	g.Expect(lowestMachineVersion([]*clusterv1.Machine{updated, old}, "v1.37.4+k0s.0")).To(Equal("v1.37.3+k0s.0"))
	g.Expect(lowestMachineVersion(nil, "v1.37.4+k0s.0")).To(Equal("v1.37.4+k0s.0"))
}
