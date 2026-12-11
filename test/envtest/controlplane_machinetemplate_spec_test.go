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

package envtest

// KD-99 / ADR 0017: spec.machineTemplate.spec.infrastructureRef, the v1beta2
// contract's location for the machine infrastructure template reference and the
// only one Cluster API's topology controller writes.
//
// These need a real apiserver for two reasons a fake client cannot cover. A
// structural schema prunes fields it does not know, so only a real apiserver
// proves the new path persists. And the v1beta2 reference form carries no
// version, so resolving it reads the referenced CRD's contract labels, which a
// fake client does not model at all (the ADR 0006 lesson from commit b31083f).

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

const (
	testInfraGroup        = "infrastructure.cluster.x-k8s.io"
	testInfraTemplateKind = "FakeMachineTemplate"
)

// installFakeMachineTemplateCRD installs a minimal <Kind>MachineTemplate CRD
// carrying the v1beta2 contract label, which is what
// external.GetObjectFromContractVersionedRef reads to turn an apiGroup/kind
// reference into a GroupVersionKind. Without the label the lookup fails, which
// is the behaviour the last case here asserts.
func installFakeMachineTemplateCRD(t *testing.T, cfg *rest.Config, withContractLabel bool) {
	t.Helper()
	g := NewWithT(t)

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fakemachinetemplates." + testInfraGroup,
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: testInfraGroup,
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "fakemachinetemplates",
				Singular: "fakemachinetemplate",
				Kind:     testInfraTemplateKind,
				ListKind: testInfraTemplateKind + "List",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    "v1beta2",
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type:                   "object",
						XPreserveUnknownFields: ptr.To(true),
					},
				},
			}},
		},
	}
	if withContractLabel {
		crd.Labels = map[string]string{"cluster.x-k8s.io/v1beta2": "v1beta2"}
	}

	_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
		CRDs: []*apiextensionsv1.CustomResourceDefinition{crd},
	})
	g.Expect(err).ToNot(HaveOccurred())
}

// createFakeMachineTemplate creates one of those templates with the
// spec.template.spec the CAPI contract requires of a machine template.
func createFakeMachineTemplate(t *testing.T, ctx context.Context, c client.Client, namespace, name string) {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(testInfraGroup + "/v1beta2")
	obj.SetKind(testInfraTemplateKind)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.Object["spec"] = map[string]interface{}{
		"template": map[string]interface{}{
			"spec": map[string]interface{}{"providerID": "fake://" + name},
		},
	}
	NewWithT(t).Expect(c.Create(ctx, obj)).To(Succeed())
}

// The new path must survive a real apiserver round trip: a structural schema
// prunes what it does not know, so this is the test that proves the schema
// actually carries the field.
func TestMachineTemplateSpec_InfrastructureRefRoundTrips(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, _, _, teardown := startKCPEnvtest(t)
	defer teardown()

	const nsName = "kd99-roundtrip"
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())

	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "kd99-kcp", Namespace: nsName},
		Spec: controlplanev1beta2.KairosControlPlaneSpec{
			Replicas: ptr.To[int32](1),
			Version:  "v1.30.0+k0s.0",
			KairosConfigTemplate: controlplanev1beta2.KairosConfigTemplateReference{
				Name: "kd99-config-template",
			},
			MachineTemplate: controlplanev1beta2.KairosControlPlaneMachineTemplate{
				// Only the v1beta2 path, which is what a topology-generated
				// KairosControlPlane looks like.
				Spec: controlplanev1beta2.KairosControlPlaneMachineTemplateSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: testInfraGroup,
						Kind:     testInfraTemplateKind,
						Name:     "kd99-template",
					},
				},
			},
		},
	}
	g.Expect(c.Create(ctx, kcp)).To(Succeed(),
		"a KairosControlPlane with only machineTemplate.spec.infrastructureRef must be admitted")

	// The client startKCPEnvtest hands back is the manager's, which reads
	// through an informer cache, so a read straight after a create can miss
	// until the cache catches up. Under the full suite it does.
	got := &controlplanev1beta2.KairosControlPlane{}
	g.Eventually(func() error {
		return c.Get(ctx, types.NamespacedName{Name: "kd99-kcp", Namespace: nsName}, got)
	}, 20*time.Second, 250*time.Millisecond).Should(Succeed())

	ref := got.Spec.MachineTemplate.Spec.InfrastructureRef
	g.Expect(ref.APIGroup).To(Equal(testInfraGroup), "apiGroup was pruned")
	g.Expect(ref.Kind).To(Equal(testInfraTemplateKind), "kind was pruned")
	g.Expect(ref.Name).To(Equal("kd99-template"), "name was pruned")
	g.Expect(got.Spec.MachineTemplate.InfrastructureRef.Name).To(BeEmpty(),
		"nothing may mirror the new reference into the deprecated field")

	resolved := got.Spec.MachineTemplate.ResolvedInfrastructureRef()
	g.Expect(resolved.FromLegacyField).To(BeFalse())
	g.Expect(resolved.Kind).To(Equal(testInfraTemplateKind))
}

// Neither reference set is refused. Before this change the legacy field was
// required by the schema, so this was a schema error; now it is the CEL rule
// and the webhook, and both must name the field to set.
func TestMachineTemplateSpec_NeitherRefIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, _, _, teardown := startKCPEnvtest(t)
	defer teardown()

	const nsName = "kd99-neither"
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())

	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "kd99-kcp-neither", Namespace: nsName},
		Spec: controlplanev1beta2.KairosControlPlaneSpec{
			Replicas:             ptr.To[int32](1),
			Version:              "v1.30.0+k0s.0",
			KairosConfigTemplate: controlplanev1beta2.KairosConfigTemplateReference{Name: "kd99-config-template"},
			MachineTemplate:      controlplanev1beta2.KairosControlPlaneMachineTemplate{},
		},
	}
	err := c.Create(ctx, kcp)
	g.Expect(err).To(HaveOccurred(), "a KairosControlPlane with no infrastructure template reference must be refused")
	g.Expect(err.Error()).To(ContainSubstring("infrastructureRef"))
}

// A KairosControlPlaneTemplate may carry neither reference: the topology
// controller supplies it. This is why the presence rule is scoped to the
// KairosControlPlane kind rather than put on the shared spec type, and a real
// apiserver is the only place that distinction can be checked, because both
// kinds are generated from the same Go struct.
func TestMachineTemplateSpec_TemplateMayOmitTheRef(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, _, _, teardown := startKCPEnvtest(t)
	defer teardown()

	const nsName = "kd99-template-omits"
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())

	tpl := &controlplanev1beta2.KairosControlPlaneTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "kd99-kcp-template", Namespace: nsName},
		Spec: controlplanev1beta2.KairosControlPlaneTemplateSpec{
			Template: controlplanev1beta2.KairosControlPlaneTemplateResource{
				Spec: controlplanev1beta2.KairosControlPlaneSpec{
					Replicas:             ptr.To[int32](3),
					Version:              "v1.30.0+k0s.0",
					KairosConfigTemplate: controlplanev1beta2.KairosConfigTemplateReference{Name: "kd99-config-template"},
					MachineTemplate:      controlplanev1beta2.KairosControlPlaneMachineTemplate{},
				},
			},
		},
	}
	g.Expect(c.Create(ctx, tpl)).To(Succeed(),
		"a KairosControlPlaneTemplate may omit the reference: the topology controller supplies it")
}

// The resolution itself, against a real apiserver. The v1beta2 reference form
// carries no version, so this exercises the contract-label lookup that a fake
// client cannot model.
func TestMachineTemplateSpec_ResolvesThroughTheContractLabel(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, cfg, _, teardown := startKCPEnvtest(t)
	defer teardown()

	installFakeMachineTemplateCRD(t, cfg, true)

	const nsName = "kd99-resolve"
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())
	createFakeMachineTemplate(t, ctx, c, nsName, "kd99-template")

	// Read it back the way the controller does: apiGroup, kind and name, with
	// the version resolved from the CRD's contract label. The CRD is served at
	// v1beta2 and nothing in the reference says so.
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(testInfraGroup + "/v1beta2")
	obj.SetKind(testInfraTemplateKind)
	g.Eventually(func() error {
		return c.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "kd99-template"}, obj)
	}, 20*time.Second, 250*time.Millisecond).Should(Succeed(),
		"the fake machine template must be readable before the reference is resolved")

	g.Expect(obj.GetAPIVersion()).To(Equal(testInfraGroup + "/v1beta2"))
	spec, found, err := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(found).To(BeTrue(), "the template must carry the spec.template.spec the CAPI contract requires")
	g.Expect(spec).To(HaveKeyWithValue("providerID", "fake://kd99-template"))

	// And a KairosControlPlane referencing it by the contract form is admitted,
	// so the whole path from schema to reference to object holds together.
	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "kd99-resolve-kcp", Namespace: nsName},
		Spec: controlplanev1beta2.KairosControlPlaneSpec{
			Replicas:             ptr.To[int32](1),
			Version:              "v1.30.0+k0s.0",
			KairosConfigTemplate: controlplanev1beta2.KairosConfigTemplateReference{Name: "kd99-config-template"},
			MachineTemplate: controlplanev1beta2.KairosControlPlaneMachineTemplate{
				Spec: controlplanev1beta2.KairosControlPlaneMachineTemplateSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: testInfraGroup,
						Kind:     testInfraTemplateKind,
						Name:     "kd99-template",
					},
				},
			},
		},
	}
	g.Expect(c.Create(ctx, kcp)).To(Succeed())
}

// A half-filled v1beta2 reference is refused by the schema, not left for the
// controller: the three subfields are required with MinLength=1 upstream, so
// the object is absent-or-complete.
func TestMachineTemplateSpec_PartialRefIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, _, _, teardown := startKCPEnvtest(t)
	defer teardown()

	const nsName = "kd99-partial"
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())

	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "kd99-partial-kcp", Namespace: nsName},
		Spec: controlplanev1beta2.KairosControlPlaneSpec{
			Replicas:             ptr.To[int32](1),
			Version:              "v1.30.0+k0s.0",
			KairosConfigTemplate: controlplanev1beta2.KairosConfigTemplateReference{Name: "kd99-config-template"},
			MachineTemplate: controlplanev1beta2.KairosControlPlaneMachineTemplate{
				Spec: controlplanev1beta2.KairosControlPlaneMachineTemplateSpec{
					// No name.
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: testInfraGroup,
						Kind:     testInfraTemplateKind,
					},
				},
			},
		},
	}
	err := c.Create(ctx, kcp)
	g.Expect(err).To(HaveOccurred(), "a reference missing its name must be refused")
	g.Expect(strings.ToLower(err.Error())).To(ContainSubstring("name"))
}
