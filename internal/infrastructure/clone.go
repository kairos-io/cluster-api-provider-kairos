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

package infrastructure

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// CloneInfrastructureMachine clones an infrastructure machine template into a new machine resource
func CloneInfrastructureMachine(ctx context.Context, c client.Client, scheme *runtime.Scheme, templateRef corev1.ObjectReference, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	logger := log.FromContext(ctx)

	// Log the template reference for debugging
	logger.Info("Cloning infrastructure machine",
		"kind", templateRef.Kind,
		"group", templateRef.GroupVersionKind().Group,
		"version", templateRef.GroupVersionKind().Version,
		"name", templateRef.Name,
		"namespace", templateRef.Namespace)

	// Get the template object
	templateObj, err := getTemplateObject(ctx, c, templateRef)
	if err != nil {
		return nil, fmt.Errorf("failed to get infrastructure template: %w", err)
	}

	return CloneInfrastructureMachineFromTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
}

// CloneInfrastructureMachineFromTemplate clones an already-fetched
// <Kind>MachineTemplate into the <Kind>Machine the CAPI contract pairs it with.
//
// It takes the object rather than a reference because the v1beta2 contract's
// reference form (apiGroup/kind/name, no version) cannot be turned into a
// GroupVersionKind without reading the referenced CRD's contract labels. The
// caller resolves the reference however its own field says to, and this works
// from the result either way.
func CloneInfrastructureMachineFromTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, templateObj *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	logger := log.FromContext(ctx)

	// Clone based on infrastructure provider type. The kind comes from the
	// object itself, which is authoritative: the same reason the generic case
	// below takes group and version from it.
	kind := templateObj.GetKind()
	logger.Info("Processing infrastructure template", "kind", kind)

	switch kind {
	case "DockerMachineTemplate":
		return cloneDockerMachineTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
	case "VSphereMachineTemplate":
		return cloneVSphereMachineTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
	case "KubevirtMachineTemplate", "KubeVirtMachineTemplate":
		logger.Info("Cloning KubevirtMachineTemplate", "machineName", machineName)
		return cloneKubevirtMachineTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
	case "Metal3MachineTemplate":
		return cloneMetal3MachineTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
	case "KairosFleetMachineTemplate":
		return cloneKairosFleetMachineTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
	default:
		// Any other CAPI-conformant infrastructure provider. The provider contract
		// requires <Kind>MachineTemplate.spec.template.spec to be the spec of the
		// <Kind>Machine it produces, which is exactly what the cases above do, so a
		// kind we have never heard of needs no bespoke code. Erroring here instead
		// meant every new infrastructure provider was locked out until this switch
		// was edited — the same defect that blocked KairosFleetMachineTemplate in
		// v0.1.0 and, before this change, Beskar7MachineTemplate.
		//
		// The named cases stay because they carry behaviour this cannot infer: a
		// fallback apiVersion for templates fetched without one, and KubeVirt's
		// cloud-init filtering.
		logger.Info("Cloning via the generic template contract", "kind", kind)
		return cloneGenericMachineTemplate(ctx, c, scheme, templateObj, machineName, namespace, labels, annotations)
	}
}

// cloneGenericMachineTemplate clones any <Kind>MachineTemplate into the
// <Kind>Machine the CAPI contract pairs it with, by stripping the "Template"
// suffix and copying spec.template.spec verbatim.
//
// Group and version come from the template object itself rather than a hardcoded
// default: for an unknown provider we have no basis to guess a version, and the
// object we were handed is authoritative.
func cloneGenericMachineTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, template *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	gvk := template.GroupVersionKind()

	machineKind, ok := strings.CutSuffix(gvk.Kind, "Template")
	if !ok || machineKind == "" {
		return nil, fmt.Errorf("cannot derive an infrastructure machine kind from %q: "+
			"the CAPI contract requires the template kind to be the machine kind plus a %q suffix", gvk.Kind, "Template")
	}
	if gvk.Version == "" {
		return nil, fmt.Errorf("infrastructure template %s/%s has no apiVersion; cannot determine the machine apiVersion", namespace, template.GetName())
	}

	machine := &unstructured.Unstructured{}
	machine.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   gvk.Group,
		Version: gvk.Version,
		Kind:    machineKind,
	})
	machine.SetName(machineName)
	machine.SetNamespace(namespace)
	machine.SetLabels(labels)
	machine.SetAnnotations(annotations)

	// Copy spec from template. An absent spec.template.spec is left alone rather
	// than treated as an error, matching the named cases: some providers have a
	// legitimately empty machine spec and take everything from the template's
	// metadata or from the claimed host.
	if spec, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec"); ok {
		if err := unstructured.SetNestedMap(machine.UnstructuredContent(), spec, "spec"); err != nil {
			return nil, fmt.Errorf("failed to set spec: %w", err)
		}
	}

	return machine, nil
}

func getTemplateObject(ctx context.Context, c client.Client, ref corev1.ObjectReference) (*unstructured.Unstructured, error) {
	// Get the full template object as unstructured
	fullObj := &unstructured.Unstructured{}
	fullObj.SetGroupVersionKind(ref.GroupVersionKind())

	key := client.ObjectKey{
		Namespace: ref.Namespace,
		Name:      ref.Name,
	}

	if err := c.Get(ctx, key, fullObj); err != nil {
		return nil, err
	}

	return fullObj, nil
}

func cloneDockerMachineTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, template *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	// For CAPD, we create a DockerMachine from DockerMachineTemplate
	// This is a simplified version - in production, you'd use the actual CAPD types

	// Create unstructured DockerMachine
	dockerMachine := &unstructured.Unstructured{}
	dockerMachine.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "infrastructure.cluster.x-k8s.io",
		Version: "v1beta1",
		Kind:    "DockerMachine",
	})

	dockerMachine.SetName(machineName)
	dockerMachine.SetNamespace(namespace)
	dockerMachine.SetLabels(labels)
	dockerMachine.SetAnnotations(annotations)

	// Copy spec from template
	if spec, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec"); ok {
		if err := unstructured.SetNestedMap(dockerMachine.UnstructuredContent(), spec, "spec"); err != nil {
			return nil, fmt.Errorf("failed to set spec: %w", err)
		}
	}

	return dockerMachine, nil
}

func cloneVSphereMachineTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, template *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	// For CAPV, we create a VSphereMachine from VSphereMachineTemplate
	// This is a simplified version - in production, you'd use the actual CAPV types

	vsphereMachine := &unstructured.Unstructured{}
	vsphereMachine.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "infrastructure.cluster.x-k8s.io",
		Version: "v1beta1",
		Kind:    "VSphereMachine",
	})

	vsphereMachine.SetName(machineName)
	vsphereMachine.SetNamespace(namespace)
	vsphereMachine.SetLabels(labels)
	vsphereMachine.SetAnnotations(annotations)

	// Copy spec from template
	if spec, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec"); ok {
		if err := unstructured.SetNestedMap(vsphereMachine.UnstructuredContent(), spec, "spec"); err != nil {
			return nil, fmt.Errorf("failed to set spec: %w", err)
		}
	}

	return vsphereMachine, nil
}

func cloneMetal3MachineTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, template *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	// For CAPM3, create a Metal3Machine from Metal3MachineTemplate.
	// Metal3Machine.spec is a verbatim copy of spec.template.spec — identical
	// to the CAPV/CAPD pattern. We derive the API version from the template ref
	// so we are tolerant of both v1beta1 and v1beta2 Metal3MachineTemplate objects,
	// defaulting to v1beta2 (CAPM3 v1.13+, the maintainer-chosen baseline).
	metal3Machine := &unstructured.Unstructured{}
	version := template.GroupVersionKind().Version
	if version == "" {
		version = "v1beta2"
	}
	metal3Machine.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "infrastructure.cluster.x-k8s.io",
		Version: version,
		Kind:    "Metal3Machine",
	})

	metal3Machine.SetName(machineName)
	metal3Machine.SetNamespace(namespace)
	metal3Machine.SetLabels(labels)
	metal3Machine.SetAnnotations(annotations)

	// Copy spec from template
	if spec, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec"); ok {
		if err := unstructured.SetNestedMap(metal3Machine.UnstructuredContent(), spec, "spec"); err != nil {
			return nil, fmt.Errorf("failed to set spec: %w", err)
		}
	}

	return metal3Machine, nil
}

func cloneKairosFleetMachineTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, template *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	// For the Kairos fleet provider (cluster-api-provider-kairos-fleet), create a
	// KairosFleetMachine from a KairosFleetMachineTemplate. KairosFleetMachine.spec
	// is a verbatim copy of spec.template.spec (the AuroraBoot `group` to claim
	// from) — the same pattern as CAPV/CAPD/CAPM3. Derive the API version from the
	// template ref, defaulting to v1alpha1 (the fleet provider's storage version).
	// See ADR 0008.
	fleetMachine := &unstructured.Unstructured{}
	version := template.GroupVersionKind().Version
	if version == "" {
		version = "v1alpha1"
	}
	fleetMachine.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "infrastructure.cluster.x-k8s.io",
		Version: version,
		Kind:    "KairosFleetMachine",
	})

	fleetMachine.SetName(machineName)
	fleetMachine.SetNamespace(namespace)
	fleetMachine.SetLabels(labels)
	fleetMachine.SetAnnotations(annotations)

	// Copy spec from template
	if spec, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec"); ok {
		if err := unstructured.SetNestedMap(fleetMachine.UnstructuredContent(), spec, "spec"); err != nil {
			return nil, fmt.Errorf("failed to set spec: %w", err)
		}
	}

	return fleetMachine, nil
}

func cloneKubevirtMachineTemplate(ctx context.Context, c client.Client, scheme *runtime.Scheme, template *unstructured.Unstructured, machineName, namespace string, labels, annotations map[string]string) (client.Object, error) {
	// For CAPK, we create a KubevirtMachine from KubevirtMachineTemplate

	kubevirtMachine := &unstructured.Unstructured{}
	version := template.GroupVersionKind().Version
	if version == "" {
		version = "v1alpha1"
	}
	kubevirtMachine.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "infrastructure.cluster.x-k8s.io",
		Version: version,
		Kind:    "KubevirtMachine",
	})

	kubevirtMachine.SetName(machineName)
	kubevirtMachine.SetNamespace(namespace)
	kubevirtMachine.SetLabels(labels)
	kubevirtMachine.SetAnnotations(annotations)

	// Copy virtualMachineBootstrapCheck from template (e.g. checkStrategy: none to bypass SSH sentinel check)
	// Template: spec.template.spec.virtualMachineBootstrapCheck -> KubevirtMachine: spec.virtualMachineBootstrapCheck
	// Default to "none" when not set - kubeconfig push avoids SSH; SSH often fails in bridged/Virtio setups
	bootstrapCheck := map[string]interface{}{"checkStrategy": "none"}
	if fromTemplate, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec", "virtualMachineBootstrapCheck"); ok && len(fromTemplate) > 0 {
		bootstrapCheck = fromTemplate
	}
	if err := unstructured.SetNestedMap(kubevirtMachine.UnstructuredContent(), bootstrapCheck, "spec", "virtualMachineBootstrapCheck"); err != nil {
		return nil, fmt.Errorf("failed to set virtualMachineBootstrapCheck: %w", err)
	}

	// Copy the virtualMachineTemplate.spec from the template
	// Template structure: spec.template.spec.virtualMachineTemplate.spec
	// KubevirtMachine structure: spec.virtualMachineTemplate.spec
	if vmTemplateSpec, ok, _ := unstructured.NestedMap(template.UnstructuredContent(), "spec", "template", "spec", "virtualMachineTemplate", "spec"); ok {
		// Copy running field if present
		if running, ok, _ := unstructured.NestedBool(vmTemplateSpec, "running"); ok {
			if err := unstructured.SetNestedField(kubevirtMachine.UnstructuredContent(), running, "spec", "virtualMachineTemplate", "spec", "running"); err != nil {
				return nil, fmt.Errorf("failed to set running field: %w", err)
			}
		}

		// Remove cloudInitNoCloud volumes - CAPK will add CloudInitConfigDrive volume itself
		if templateSpec, ok := vmTemplateSpec["template"].(map[string]interface{}); ok {
			if volumes, ok := templateSpec["volumes"].([]interface{}); ok {
				filteredVolumes := []interface{}{}
				for _, vol := range volumes {
					if volMap, ok := vol.(map[string]interface{}); ok {
						// Skip cloudInitNoCloud volumes - CAPK will add its own CloudInitConfigDrive volume
						if _, hasCloudInitNoCloud := volMap["cloudInitNoCloud"]; !hasCloudInitNoCloud {
							filteredVolumes = append(filteredVolumes, vol)
						}
					} else {
						filteredVolumes = append(filteredVolumes, vol)
					}
				}
				templateSpec["volumes"] = filteredVolumes
			}
			// Also remove cloudinitdisk from disks if present - CAPK will add its own disk
			if devices, ok := templateSpec["domain"].(map[string]interface{}); ok {
				if devs, ok := devices["devices"].(map[string]interface{}); ok {
					if disks, ok := devs["disks"].([]interface{}); ok {
						filteredDisks := []interface{}{}
						for _, disk := range disks {
							if diskMap, ok := disk.(map[string]interface{}); ok {
								if name, ok := diskMap["name"].(string); ok && name == "cloudinitdisk" {
									// Skip cloudinitdisk - CAPK will add its own disk
									continue
								}
							}
							filteredDisks = append(filteredDisks, disk)
						}
						devs["disks"] = filteredDisks
					}
				}
			}
		}
		// Set as virtualMachineTemplate.spec in the KubevirtMachine
		if err := unstructured.SetNestedMap(kubevirtMachine.UnstructuredContent(), vmTemplateSpec, "spec", "virtualMachineTemplate", "spec"); err != nil {
			return nil, fmt.Errorf("failed to set spec: %w", err)
		}
	}

	return kubevirtMachine, nil
}
