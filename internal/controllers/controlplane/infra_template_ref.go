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

package controlplane

// Resolving the machine infrastructure template reference, from either of the
// two spec fields that may carry it (KD-99, ADR 0017).
//
// spec.machineTemplate.spec.infrastructureRef is the v1beta2 contract's
// location and the only one Cluster API's topology controller writes, so it is
// what a ClusterClass drives. spec.machineTemplate.infrastructureRef is the
// deprecated v1beta1 location, still accepted for existing objects and for the
// clusterctl cluster templates that set it.
//
// The split between the two halves is deliberate. Choosing which field applies
// is a pure function of the spec and lives on the API type as
// ResolvedInfrastructureRef, so webhooks and tests can use it without a client.
// Turning the result into an object needs an API call, because the v1beta2 form
// carries apiGroup/kind/name and no version: the version comes from the
// referenced CRD's contract labels. That half is here.

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

// resolveInfraTemplate fetches the machine infrastructure template that ref
// names.
//
// On the v1beta2 path it goes through external.GetObjectFromContractVersionedRef,
// which resolves the API version from the referenced CRD's contract labels. That
// read is why the controller's ClusterRole carries get/list/watch on
// customresourcedefinitions (commit b31083f).
//
// On the legacy path the reference already carries an apiVersion, so it is a
// plain Get on that GroupVersionKind. Keeping the two apart matters: a version
// cannot be synthesised from an apiGroup, and guessing one would produce a
// wrong GVK and a confusing not-found.
func (r *KairosControlPlaneReconciler) resolveInfraTemplate(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, ref controlplanev1beta2.InfraTemplateRef) (*unstructured.Unstructured, error) {
	if !ref.IsDefined() {
		// The CEL rule and the webhook both require one of the two references,
		// so this is only reachable with admission out of the path.
		return nil, fmt.Errorf("machineTemplate has no infrastructure template reference: set machineTemplate.spec.infrastructureRef")
	}

	if ref.FromLegacyField {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind))
		key := types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}
		if err := r.Get(ctx, key, obj); err != nil {
			return nil, fmt.Errorf("failed to get infrastructure template %s %s/%s: %w", ref.Kind, ref.Namespace, ref.Name, err)
		}
		return obj, nil
	}

	obj, err := external.GetObjectFromContractVersionedRef(ctx, r.Client, clusterv1.ContractVersionedObjectReference{
		APIGroup: ref.APIGroup,
		Kind:     ref.Kind,
		Name:     ref.Name,
	}, kcp.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get infrastructure template %s %s/%s via the %s contract reference: %w",
			ref.Kind, kcp.Namespace, ref.Name, ref.APIGroup, err)
	}
	return obj, nil
}

// infraTemplateObjectRef returns the machine infrastructure template as a
// corev1.ObjectReference, which is what the owner-reference path works in.
//
// The legacy field already is one. The v1beta2 form carries no version, and an
// owner-reference read needs a GroupVersionKind, so the version is resolved the
// only way it can be: by fetching the object through the contract reference and
// taking the apiVersion it came back with.
//
// A reference that cannot be resolved is not this path's error to report. It
// returns an empty reference, the caller skips it, and the clone path reports
// the same problem with far better context. That mirrors what
// ensureTemplateOwnedByCluster already does for a template whose object or CRD
// is absent.
func (r *KairosControlPlaneReconciler) infraTemplateObjectRef(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane) (corev1.ObjectReference, error) {
	ref := kcp.Spec.MachineTemplate.ResolvedInfrastructureRef()
	if !ref.IsDefined() {
		return corev1.ObjectReference{}, nil
	}
	if ref.FromLegacyField {
		return kcp.Spec.MachineTemplate.InfrastructureRef, nil
	}

	obj, err := r.resolveInfraTemplate(ctx, kcp, ref)
	if err != nil {
		ctrllog.FromContext(ctx).V(4).Info("Cannot resolve the infrastructure template for an owner reference yet",
			"kind", ref.Kind, "name", ref.Name, "reason", err.Error())
		return corev1.ObjectReference{}, nil
	}
	return corev1.ObjectReference{
		APIVersion: obj.GetAPIVersion(),
		Kind:       obj.GetKind(),
		Name:       obj.GetName(),
		Namespace:  obj.GetNamespace(),
	}, nil
}
