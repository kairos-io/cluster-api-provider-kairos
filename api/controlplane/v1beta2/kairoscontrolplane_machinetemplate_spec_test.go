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

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func contractRef(kind, name string) clusterv1.ContractVersionedObjectReference {
	return clusterv1.ContractVersionedObjectReference{
		APIGroup: "infrastructure.cluster.x-k8s.io",
		Kind:     kind,
		Name:     name,
	}
}

// The v1beta2 path wins when both are set, because it is the only one Cluster
// API's topology controller writes: a KairosControlPlane generated from a
// template that carried a legacy reference has both, and the topology's value
// is the current one.
func TestResolvedInfrastructureRef(t *testing.T) {
	legacy := corev1.ObjectReference{
		APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
		Kind:       "VSphereMachineTemplate",
		Name:       "legacy-template",
		Namespace:  "default",
	}

	tests := []struct {
		name          string
		template      KairosControlPlaneMachineTemplate
		wantKind      string
		wantName      string
		wantGroup     string
		wantVersion   string
		wantNamespace string
		wantLegacy    bool
		wantDefined   bool
	}{
		{
			name:        "only the v1beta2 path",
			template:    KairosControlPlaneMachineTemplate{Spec: KairosControlPlaneMachineTemplateSpec{InfrastructureRef: contractRef("Beskar7MachineTemplate", "cp-template")}},
			wantKind:    "Beskar7MachineTemplate",
			wantName:    "cp-template",
			wantGroup:   "infrastructure.cluster.x-k8s.io",
			wantDefined: true,
			// No apiVersion and no namespace: the contract form carries
			// neither, and the version is looked up from the CRD's labels.
		},
		{
			name:          "only the deprecated path",
			template:      KairosControlPlaneMachineTemplate{InfrastructureRef: legacy},
			wantKind:      "VSphereMachineTemplate",
			wantName:      "legacy-template",
			wantGroup:     "infrastructure.cluster.x-k8s.io",
			wantVersion:   "infrastructure.cluster.x-k8s.io/v1beta1",
			wantNamespace: "default",
			wantLegacy:    true,
			wantDefined:   true,
		},
		{
			name: "both set: the v1beta2 path wins",
			template: KairosControlPlaneMachineTemplate{
				InfrastructureRef: legacy,
				Spec:              KairosControlPlaneMachineTemplateSpec{InfrastructureRef: contractRef("Beskar7MachineTemplate", "topology-template")},
			},
			wantKind:    "Beskar7MachineTemplate",
			wantName:    "topology-template",
			wantGroup:   "infrastructure.cluster.x-k8s.io",
			wantDefined: true,
		},
		{
			// infrastructureRef: {} is schema-valid and always has been, since
			// every subfield of ObjectReference is optional. It names nothing.
			name:        "neither set",
			template:    KairosControlPlaneMachineTemplate{},
			wantLegacy:  true,
			wantDefined: false,
		},
		{
			// A half-filled v1beta2 reference cannot reach the controller
			// through the schema, but the accessor must not treat it as set
			// either, or it would shadow a usable legacy reference.
			name: "a v1beta2 reference with no name falls through to the deprecated one",
			template: KairosControlPlaneMachineTemplate{
				InfrastructureRef: legacy,
				Spec:              KairosControlPlaneMachineTemplateSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: "infrastructure.cluster.x-k8s.io", Kind: "Beskar7MachineTemplate"}},
			},
			wantKind:      "VSphereMachineTemplate",
			wantName:      "legacy-template",
			wantGroup:     "infrastructure.cluster.x-k8s.io",
			wantVersion:   "infrastructure.cluster.x-k8s.io/v1beta1",
			wantNamespace: "default",
			wantLegacy:    true,
			wantDefined:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.template.ResolvedInfrastructureRef()
			if got.Kind != tc.wantKind || got.Name != tc.wantName {
				t.Errorf("kind/name = %q/%q, want %q/%q", got.Kind, got.Name, tc.wantKind, tc.wantName)
			}
			if got.APIGroup != tc.wantGroup {
				t.Errorf("apiGroup = %q, want %q", got.APIGroup, tc.wantGroup)
			}
			if got.APIVersion != tc.wantVersion {
				t.Errorf("apiVersion = %q, want %q", got.APIVersion, tc.wantVersion)
			}
			if got.Namespace != tc.wantNamespace {
				t.Errorf("namespace = %q, want %q", got.Namespace, tc.wantNamespace)
			}
			if got.FromLegacyField != tc.wantLegacy {
				t.Errorf("FromLegacyField = %v, want %v", got.FromLegacyField, tc.wantLegacy)
			}
			if got.IsDefined() != tc.wantDefined {
				t.Errorf("IsDefined() = %v, want %v", got.IsDefined(), tc.wantDefined)
			}
		})
	}
}

// A KairosControlPlane with neither reference is rejected, and the message
// points at the field to set rather than at the deprecated one.
func TestKairosControlPlane_Validate_RequiresAnInfrastructureRef(t *testing.T) {
	kcp := newValidKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	kcp.Spec.MachineTemplate.Spec = KairosControlPlaneMachineTemplateSpec{}

	err := kcp.validate()
	if err == nil {
		t.Fatal("a KairosControlPlane with no infrastructure template reference must be rejected")
	}
	if !strings.Contains(err.Error(), "spec.machineTemplate.spec.infrastructureRef") {
		t.Fatalf("the error must name the field to set, got: %v", err)
	}
}

// The v1beta2 path alone satisfies the requirement: the whole point is that a
// KairosControlPlane the topology controller generated has only that one.
func TestKairosControlPlane_Validate_AcceptsTheV1Beta2RefAlone(t *testing.T) {
	kcp := newValidKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	kcp.Spec.MachineTemplate.Spec = KairosControlPlaneMachineTemplateSpec{
		InfrastructureRef: contractRef("Beskar7MachineTemplate", "cp-template"),
	}

	if err := kcp.validate(); err != nil {
		t.Fatalf("a KairosControlPlane with only the v1beta2 reference must be accepted, got: %v", err)
	}
}

// The deprecated field carries a namespace and the cross-namespace rule still
// applies to it. The v1beta2 form carries none, so there is nothing to refuse.
func TestKairosControlPlane_Validate_CrossNamespaceRuleIsLegacyOnly(t *testing.T) {
	kcp := newValidKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	kcp.Spec.MachineTemplate.Spec = KairosControlPlaneMachineTemplateSpec{
		InfrastructureRef: contractRef("Beskar7MachineTemplate", "cp-template"),
	}
	if err := kcp.validate(); err != nil {
		t.Fatalf("the v1beta2 reference has no namespace to refuse, got: %v", err)
	}
}

// Both set and in agreement is silent. Both set and disagreeing warns, because
// only one of them is in effect, but it is not rejected: that is the state a
// topology-generated KairosControlPlane legitimately lands in.
func TestWarnBothInfrastructureRefs(t *testing.T) {
	withBoth := func(legacyName, newName string) *KairosControlPlane {
		kcp := newValidKCP()
		kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{
			APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
			Kind:       "Beskar7MachineTemplate",
			Name:       legacyName,
		}
		kcp.Spec.MachineTemplate.Spec = KairosControlPlaneMachineTemplateSpec{
			InfrastructureRef: contractRef("Beskar7MachineTemplate", newName),
		}
		return kcp
	}

	if w := warnBothInfrastructureRefs(withBoth("same", "same")); len(w) != 0 {
		t.Errorf("two references naming the same template must not warn, got: %v", w)
	}

	w := warnBothInfrastructureRefs(withBoth("old-template", "new-template"))
	if len(w) != 1 {
		t.Fatalf("got %d warnings, want 1", len(w))
	}
	for _, want := range []string{"new-template", "old-template", "Only the former is used"} {
		if !strings.Contains(w[0], want) {
			t.Errorf("warning must mention %q, got: %s", want, w[0])
		}
	}

	// Only one set is the ordinary case and says nothing.
	only := newValidKCP()
	only.Spec.MachineTemplate.Spec = KairosControlPlaneMachineTemplateSpec{}
	if w := warnBothInfrastructureRefs(only); len(w) != 0 {
		t.Errorf("one reference must not warn, got: %v", w)
	}
}

// A KairosControlPlaneTemplate with no reference at all is valid: the topology
// controller supplies it. This is why the presence rule is scoped to the
// KairosControlPlane kind and not put on the shared spec type.
func TestKairosControlPlaneTemplate_Validate_AcceptsNoInfrastructureRef(t *testing.T) {
	tpl := newValidKCPTemplate()
	tpl.Spec.Template.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	tpl.Spec.Template.Spec.MachineTemplate.Spec = KairosControlPlaneMachineTemplateSpec{}

	if err := tpl.validate(); err != nil {
		t.Fatalf("a KairosControlPlaneTemplate may omit the reference, got: %v", err)
	}
}

// An unset deprecated reference must not be serialized as `infrastructureRef: {}`.
// omitempty never omits a struct, so without omitzero every mutating webhook
// round trip wrote the empty key back: onto each KairosControlPlane that uses
// only the v1beta2 reference, and onto each KairosControlPlaneTemplate, from
// which Cluster API's topology controller then copied it into the control
// plane it generates. The e2e ClusterClass scenario found it
// (kairos-io/kairos#6293).
func TestMachineTemplate_UnsetLegacyRefIsNotSerialized(t *testing.T) {
	for name, mt := range map[string]KairosControlPlaneMachineTemplate{
		"v1beta2 reference only":    {Spec: KairosControlPlaneMachineTemplateSpec{InfrastructureRef: contractRef("KubevirtMachineTemplate", "cp")}},
		"neither, as on a template": {},
	} {
		b, err := json.Marshal(mt)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		var got map[string]any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("%s: unmarshal: %v", name, err)
		}
		if _, ok := got["infrastructureRef"]; ok {
			t.Errorf("%s: the unset deprecated reference was serialized: %s", name, b)
		}
	}

	set := KairosControlPlaneMachineTemplate{InfrastructureRef: corev1.ObjectReference{Kind: "KubevirtMachineTemplate", Name: "cp"}}
	b, err := json.Marshal(set)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"infrastructureRef":{"kind":"KubevirtMachineTemplate","name":"cp"}`) {
		t.Errorf("a set deprecated reference must still be serialized: %s", b)
	}
}
