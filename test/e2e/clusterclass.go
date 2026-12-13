/*
Copyright 2026 The Kairos CAPI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR ANY KIND, either express or implied.
See the License for the specific language governing permissions and limitations
under the License.
*/

package e2e

import (
	"context"
	"fmt"
	"time"

	"github.com/kairos-io/cluster-api-provider-kairos/internal/kubevirtenv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The ClusterClass scenario reads Clusters and Machines at v1beta2, where the
// topology condition and the contract-versioned references live.
var (
	clusterV1beta2GVR        = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "clusters"}
	machineV1beta2GVR        = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "machines"}
	clusterClassGVR          = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "clusterclasses"}
	kcpTemplateGVR           = schema.GroupVersionResource{Group: "controlplane.cluster.x-k8s.io", Version: "v1beta2", Resource: "kairoscontrolplanetemplates"}
	kubevirtClusterTmplGVR   = schema.GroupVersionResource{Group: "infrastructure.cluster.x-k8s.io", Version: "v1alpha1", Resource: "kubevirtclustertemplates"}
	clusterClassControlPlane = "kairos-cc"
)

const (
	// topologyVersion is the Cluster's spec.topology.version, and
	// kcpTemplateVersion the version the KairosControlPlaneTemplate's schema
	// forces it to carry. They differ on purpose.
	topologyVersion    = "v1.35.4+k3s1"
	kcpTemplateVersion = "v1.34.1+k3s1"
)

// clusterClassManifests is a ClusterClass whose control plane is a
// KairosControlPlaneTemplate on KubeVirt, and the templates it names.
//
// The KairosControlPlaneTemplate sets no machine infrastructure reference of
// either kind: the topology controller must supply it, and for a control plane
// on the v1beta2 contract it writes only spec.machineTemplate.spec.infrastructureRef
// (kairos-io/kairos#6293). Its version is required by the schema, and is
// deliberately not the Cluster's topology version, so the scenario can check
// the topology version is the one the generated control plane gets.
//
// The VM is never meant to boot. This scenario proves that the topology
// controller can produce a KairosControlPlane and that the KairosControlPlane
// controller can turn its reference into an infrastructure Machine; the
// single-node scenario already proves a Kairos node comes up on KubeVirt. So the
// VM template is Halted and tiny, and the Kairos image is not needed.
func clusterClassManifests(namespace string) string {
	return fmt.Sprintf(`apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: KubevirtClusterTemplate
metadata:
  name: %[2]s-cluster
  namespace: %[1]s
spec:
  template:
    spec: {}
---
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: KubevirtMachineTemplate
metadata:
  name: %[2]s-cp-machine
  namespace: %[1]s
spec:
  template:
    spec:
      virtualMachineBootstrapCheck:
        checkStrategy: none
      virtualMachineTemplate:
        spec:
          runStrategy: Halted
          template:
            spec:
              domain:
                cpu:
                  cores: 1
                resources:
                  requests:
                    memory: 128Mi
                devices:
                  interfaces:
                  - name: default
                    masquerade: {}
              networks:
              - name: default
                pod: {}
---
apiVersion: bootstrap.cluster.x-k8s.io/v1beta2
kind: KairosConfigTemplate
metadata:
  name: %[2]s-config
  namespace: %[1]s
spec:
  template:
    spec:
      role: control-plane
      distribution: k3s
      kubernetesVersion: "v1.35.4+k3s1"
      userName: kairos
      userPassword: kairos
      userGroups:
        - admin
---
apiVersion: controlplane.cluster.x-k8s.io/v1beta2
kind: KairosControlPlaneTemplate
metadata:
  name: %[2]s-cp
  namespace: %[1]s
spec:
  template:
    spec:
      version: "%[3]s"
      distribution: k3s
      machineTemplate: {}
      kairosConfigTemplate:
        name: %[2]s-config
---
apiVersion: cluster.x-k8s.io/v1beta2
kind: ClusterClass
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  controlPlane:
    templateRef:
      apiVersion: controlplane.cluster.x-k8s.io/v1beta2
      kind: KairosControlPlaneTemplate
      name: %[2]s-cp
    machineInfrastructure:
      templateRef:
        apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
        kind: KubevirtMachineTemplate
        name: %[2]s-cp-machine
  infrastructure:
    templateRef:
      apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
      kind: KubevirtClusterTemplate
      name: %[2]s-cluster
`, namespace, clusterClassControlPlane, kcpTemplateVersion)
}

func topologyClusterManifest(namespace, name string) string {
	return fmt.Sprintf(`apiVersion: cluster.x-k8s.io/v1beta2
kind: Cluster
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  topology:
    classRef:
      name: %[3]s
    version: "%[4]s"
    controlPlane:
      replicas: 1
`, namespace, name, clusterClassControlPlane, topologyVersion)
}

// applyClusterClass creates the ClusterClass and its templates and checks each
// one exists, because ApplyManifestContent does not report a partial failure.
func applyClusterClass(env *kubevirtenv.Environment, dc dynamic.Interface, cfg *rest.Config, namespace string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	Expect(env.ApplyManifestContent(ctx, dc, cfg, []byte(clusterClassManifests(namespace)))).To(Succeed())

	for _, c := range []struct {
		gvr  schema.GroupVersionResource
		name string
	}{
		{kubevirtClusterTmplGVR, clusterClassControlPlane + "-cluster"},
		{kvMachineTemplateGVR, clusterClassControlPlane + "-cp-machine"},
		{kairosConfigTemplateGVR, clusterClassControlPlane + "-config"},
		{kcpTemplateGVR, clusterClassControlPlane + "-cp"},
		{clusterClassGVR, clusterClassControlPlane},
	} {
		_, err := dc.Resource(c.gvr).Namespace(namespace).Get(ctx, c.name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "expected %s %s/%s to exist after apply", c.gvr.Resource, namespace, c.name)
	}
}

// applyTopologyCluster creates the Cluster, retrying while the ClusterClass has
// not been reconciled yet: the Cluster webhook refuses a class whose status is
// behind its spec, and ApplyManifestContent would otherwise swallow that.
func applyTopologyCluster(ctx context.Context, env *kubevirtenv.Environment, dc dynamic.Interface, cfg *rest.Config, namespace, name string) {
	Eventually(func(g Gomega) {
		applyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		g.Expect(env.ApplyManifestContent(applyCtx, dc, cfg, []byte(topologyClusterManifest(namespace, name)))).To(Succeed())
		_, err := dc.Resource(clusterV1beta2GVR).Namespace(namespace).Get(applyCtx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
	}).WithTimeout(3 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
}

// conditionStatus returns the status of the named condition in
// status.conditions, or "" when it is not there.
func conditionStatus(obj *unstructured.Unstructured, condType string) (string, string) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != condType {
			continue
		}
		status, _ := m["status"].(string)
		msg, _ := m["message"].(string)
		return status, msg
	}
	return "", ""
}

// expectTopologyReconciled waits for the Cluster's TopologyReconciled condition
// to be True and returns the name of the control plane it generated.
func expectTopologyReconciled(ctx context.Context, dc dynamic.Interface, namespace, name string, timeout time.Duration) string {
	var cpName, lastStatus, lastMsg string
	Eventually(func(g Gomega) {
		obj, err := dc.Resource(clusterV1beta2GVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		lastStatus, lastMsg = conditionStatus(obj, "TopologyReconciled")
		_, _ = fmt.Fprintf(GinkgoWriter, "  TopologyReconciled=%q %s\n", lastStatus, lastMsg)
		g.Expect(lastStatus).To(Equal("True"), "TopologyReconciled: %s", lastMsg)

		kind, _, _ := unstructured.NestedString(obj.Object, "spec", "controlPlaneRef", "kind")
		g.Expect(kind).To(Equal("KairosControlPlane"))
		cpName, _, _ = unstructured.NestedString(obj.Object, "spec", "controlPlaneRef", "name")
		g.Expect(cpName).NotTo(BeEmpty())
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(10*time.Second).Should(Succeed(),
		"Cluster %s/%s never reported TopologyReconciled=True (last: %q %s)", namespace, name, lastStatus, lastMsg)
	return cpName
}

// expectGeneratedControlPlaneUsesTheV1beta2Reference checks the control plane
// the topology controller generated carries the machine infrastructure
// reference at the v1beta2 contract's location only, and returns the name of
// the template it names.
func expectGeneratedControlPlaneUsesTheV1beta2Reference(ctx context.Context, dc dynamic.Interface, namespace, cpName string) string {
	kcp, err := dc.Resource(kcpGVR).Namespace(namespace).Get(ctx, cpName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())

	ref, found, _ := unstructured.NestedStringMap(kcp.Object, "spec", "machineTemplate", "spec", "infrastructureRef")
	Expect(found).To(BeTrue(), "the generated KairosControlPlane has no spec.machineTemplate.spec.infrastructureRef")
	Expect(ref).To(HaveKeyWithValue("apiGroup", "infrastructure.cluster.x-k8s.io"))
	Expect(ref).To(HaveKeyWithValue("kind", "KubevirtMachineTemplate"))
	Expect(ref["name"]).NotTo(BeEmpty())

	version, _, _ := unstructured.NestedString(kcp.Object, "spec", "version")
	Expect(version).To(Equal(topologyVersion), "the topology version must override the version in the KairosControlPlaneTemplate")

	_, legacy, _ := unstructured.NestedMap(kcp.Object, "spec", "machineTemplate", "infrastructureRef")
	Expect(legacy).To(BeFalse(), "the topology controller is not expected to write the deprecated spec.machineTemplate.infrastructureRef")

	// The topology controller clones the class's template per Cluster; the
	// clone is what the control plane must be pointed at.
	_, err = dc.Resource(kvMachineTemplateGVR).Namespace(namespace).Get(ctx, ref["name"], metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "the referenced KubevirtMachineTemplate %s/%s does not exist", namespace, ref["name"])
	return ref["name"]
}

// expectControlPlaneMachineCloned waits for the KairosControlPlane controller
// to create a control-plane Machine whose infrastructure is a KubevirtMachine
// that exists, which it can only do by resolving the v1beta2 reference.
func expectControlPlaneMachineCloned(ctx context.Context, dc dynamic.Interface, namespace, clusterName string, timeout time.Duration) {
	Eventually(func(g Gomega) {
		list, err := dc.Resource(machineV1beta2GVR).Namespace(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "cluster.x-k8s.io/cluster-name=" + clusterName + ",cluster.x-k8s.io/control-plane",
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(list.Items).NotTo(BeEmpty(), "no control-plane Machine yet")

		m := list.Items[0]
		kind, _, _ := unstructured.NestedString(m.Object, "spec", "infrastructureRef", "kind")
		name, _, _ := unstructured.NestedString(m.Object, "spec", "infrastructureRef", "name")
		_, _ = fmt.Fprintf(GinkgoWriter, "  Machine %s infrastructureRef=%s/%s\n", m.GetName(), kind, name)
		g.Expect(kind).To(Equal("KubevirtMachine"))
		_, err = dc.Resource(kvMachineGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred(), "KubevirtMachine %s/%s", namespace, name)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(10 * time.Second).Should(Succeed())
}

// expectSharedConfigTemplateOwnedByClass checks the KairosConfigTemplate named
// inside the KairosControlPlaneTemplate is owned by the ClusterClass, the only
// owner that outlives every Cluster of the class (kairos-io/kairos#6336).
func expectSharedConfigTemplateOwnedByClass(ctx context.Context, dc dynamic.Interface, namespace string, timeout time.Duration) {
	Eventually(func(g Gomega) {
		tmpl, err := dc.Resource(kairosConfigTemplateGVR).Namespace(namespace).Get(ctx, clusterClassControlPlane+"-config", metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		owners := []string{}
		for _, o := range tmpl.GetOwnerReferences() {
			owners = append(owners, o.Kind+"/"+o.Name)
		}
		_, _ = fmt.Fprintf(GinkgoWriter, "  KairosConfigTemplate owners: %v\n", owners)
		g.Expect(owners).To(ContainElement("ClusterClass/" + clusterClassControlPlane))
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(5 * time.Second).Should(Succeed())
}

// deleteTopologyCluster deletes the Cluster and waits until it is gone, which
// is after the garbage collector has had its turn at what the Cluster owned.
func deleteTopologyCluster(ctx context.Context, dc dynamic.Interface, namespace, name string, timeout time.Duration) {
	err := dc.Resource(clusterV1beta2GVR).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		_, err := dc.Resource(clusterV1beta2GVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "Cluster %s/%s still exists (err=%v)", namespace, name, err)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(10 * time.Second).Should(Succeed())
}

// expectSharedConfigTemplateSurvives checks the class's KairosConfigTemplate is
// still there, and stays there, after a Cluster of the class was deleted.
func expectSharedConfigTemplateSurvives(ctx context.Context, dc dynamic.Interface, namespace string) {
	Consistently(func(g Gomega) {
		_, err := dc.Resource(kairosConfigTemplateGVR).Namespace(namespace).Get(ctx, clusterClassControlPlane+"-config", metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred(), "the ClusterClass's KairosConfigTemplate was deleted with the first Cluster")
	}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}
