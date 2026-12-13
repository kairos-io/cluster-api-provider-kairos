package controlplane

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"

	bootstrapv1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/bootstrap/v1beta2"
	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

// reconcileTemplateOwnerRefs makes the templates a KairosControlPlane references
// owned by the Cluster, mirroring KubeadmControlPlane.reconcileExternalReference.
//
// The reason is `clusterctl move`. Move carries an object only if it is linked to
// the Cluster through an OwnerReference chain, so without this the machine and
// config templates stay behind on the source management cluster while the
// KairosControlPlane arrives on the target still naming them. Observed on a real
// move between two management clusters: both templates were left behind and the
// moved control plane's infrastructureRef and kairosConfigTemplate pointed at
// objects that did not exist there, which fails the next clone with
// "failed to get infrastructure template: ... not found".
//
// The reference is deliberately NOT a controller reference. A template is shared
// by design — several control planes, or a MachineDeployment, can reference the
// same one — and a controller reference is exclusive, so claiming it would make
// the second referrer fail with "already owned by another controller". An
// ordinary owner reference also composes correctly for garbage collection:
// Kubernetes only collects an object once *every* owner is gone, so a template
// shared by two clusters survives the deletion of the first.
//
// That last argument fails for a Cluster built from a ClusterClass, which is why
// such a template is owned by the ClusterClass instead (see ensureClassTemplateOwned). The
// topology controller clones only the templates a class names directly; the
// KairosConfigTemplate named inside a KairosControlPlaneTemplate is used as is
// by every Cluster of the class and has no ClusterClass owner of its own. If the
// first Cluster were its owner, it would be its only owner, and deleting that
// Cluster would delete the template out from under every later Cluster of the
// class (kairos-io/kairos#6336).
func (r *KairosControlPlaneReconciler) reconcileTemplateOwnerRefs(ctx context.Context, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) error {
	var refs []corev1.ObjectReference
	if machineRef, err := r.infraTemplateObjectRef(ctx, kcp); err != nil {
		return err
	} else if machineRef.Name != "" {
		refs = append(refs, machineRef)
	}

	// The bootstrap template reference carries only a name in the common case;
	// fill in this provider's own group/version/kind so it resolves like any
	// other template.
	if name := kcp.Spec.KairosConfigTemplate.Name; name != "" {
		ref := corev1.ObjectReference{
			APIVersion: kcp.Spec.KairosConfigTemplate.APIVersion,
			Kind:       kcp.Spec.KairosConfigTemplate.Kind,
			Name:       name,
			Namespace:  kcp.Namespace,
		}
		if ref.APIVersion == "" {
			ref.APIVersion = bootstrapv1beta2.GroupVersion.String()
		}
		if ref.Kind == "" {
			ref.Kind = "KairosConfigTemplate"
		}
		refs = append(refs, ref)
	}

	for _, ref := range refs {
		if err := r.ensureTemplateOwned(ctx, ref, kcp.Namespace, cluster); err != nil {
			return err
		}
	}
	return nil
}

// ensureTemplateOwned adds an owner reference to one referenced template, if the
// reference names a template at all and the object exists. The owner is the
// Cluster, or, for a template the Clusters of a ClusterClass share, the
// ClusterClass (see ensureClassTemplateOwned).
func (r *KairosControlPlaneReconciler) ensureTemplateOwned(ctx context.Context, ref corev1.ObjectReference, defaultNamespace string, cluster *clusterv1.Cluster) error {
	log := ctrllog.FromContext(ctx)

	// Only templates. The same field can name a concrete InfraMachine on some
	// paths, and that object is owned by its Machine, not by the Cluster.
	if ref.Name == "" || !strings.HasSuffix(ref.Kind, clusterv1.TemplateSuffix) {
		return nil
	}

	namespace := ref.Namespace
	if namespace == "" {
		// Same defaulting the clone path uses: a reference without a namespace
		// resolves in the owner's namespace.
		namespace = defaultNamespace
	}
	// Never make the Cluster an owner of an object in another namespace.
	// Kubernetes treats an owner reference to a namespaced object in a different
	// namespace as absent, so the garbage collector would be free to delete the
	// template, which belongs to someone else. Such a reference is rejected at
	// admission and refused by the clone path; this is the last line.
	if namespace != cluster.Namespace {
		log.Info("Not taking ownership of a template in another namespace",
			"kind", ref.Kind, "name", ref.Name, "namespace", namespace, "cluster", cluster.Name)
		return nil
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(ref.GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, obj); err != nil {
		// Two ways a template can be absent, and neither is this helper's error
		// to report: the object does not exist (NotFound), or its CRD is not
		// installed at all, so the kind is not served and the REST mapper
		// refuses the request before it reaches the API server (NoKindMatch --
		// note this is *not* a NotFound). The latter is the ordinary state of a
		// cluster where the infrastructure provider has not been installed yet.
		// The clone path reports both with far better context, and failing here
		// would abort the whole reconcile and mask that message.
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get template %s %s/%s for owner reference: %w", ref.Kind, namespace, ref.Name, err)
	}

	if cluster.Spec.Topology.IsDefined() && !clonedForCluster(obj, cluster) {
		return r.ensureClassTemplateOwned(ctx, obj, cluster)
	}
	return r.ensureOwnerRef(ctx, obj, metav1.OwnerReference{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
	}, cluster)
}

// clusterctlMoveLabel makes `clusterctl move` carry an object that no
// owner-reference chain links to a moved Cluster. It is clusterctl's
// ClusterctlMoveLabel, spelled out to avoid importing clusterctl's API.
const clusterctlMoveLabel = "clusterctl.cluster.x-k8s.io/move"

// clonedForCluster reports whether the topology controller cloned this template
// for this Cluster. A clone carries the topology-owned label and the Cluster's
// name label. Both are required: a class author who builds a shared template
// from `kubectl get -o yaml` of a clone copies the labels too, and a template
// that only looks cloned must not get the Cluster as its sole owner.
func clonedForCluster(obj *unstructured.Unstructured, cluster *clusterv1.Cluster) bool {
	labels := obj.GetLabels()
	_, owned := labels[clusterv1.ClusterTopologyOwnedLabel]
	return owned && labels[clusterv1.ClusterNameLabel] == cluster.Name
}

// ensureClassTemplateOwned handles a template that a Cluster built from a
// ClusterClass references but that the topology controller did not clone for
// it. Such a template is shared by every Cluster of the class: the
// KairosConfigTemplate named inside a KairosControlPlaneTemplate, and an
// infrastructure template named there when the class has no
// machineInfrastructure of its own. If the first Cluster owned it, it would be
// its only owner and would be deleted with that Cluster (kairos-io/kairos#6336).
//
// So the ClusterClass owns it, as Cluster API's ClusterClass controller does for
// the templates a class names directly. The class outlives its Clusters, and
// `clusterctl move` carries a ClusterClass together with what it owns. An owner
// reference this Cluster got from an earlier version is left alone: with the
// class as a second owner, the garbage collector drops it when the Cluster is
// deleted instead of deleting the template.
//
// A ClusterClass in another namespace cannot be an owner (Kubernetes treats a
// cross-namespace owner reference as absent). The template is then given
// clusterctl's move label, so move still carries it, and this Cluster's own
// owner reference from an earlier version is removed, so deleting the Cluster
// no longer deletes it.
func (r *KairosControlPlaneReconciler) ensureClassTemplateOwned(ctx context.Context, obj *unstructured.Unstructured, cluster *clusterv1.Cluster) error {
	log := ctrllog.FromContext(ctx)
	classKey := cluster.GetClassKey()

	if classKey.Namespace != obj.GetNamespace() {
		return r.markClassTemplateForMove(ctx, obj, cluster)
	}

	// Already owned by a ClusterClass of this name: nothing to do, and no read
	// of the class on every reconcile. A name match is enough; had the class
	// been deleted and recreated, the garbage collector would have deleted the
	// template with the old one.
	for _, o := range obj.GetOwnerReferences() {
		if o.Kind == "ClusterClass" && o.Name == classKey.Name && ownerGroup(o) == clusterv1.GroupVersion.Group {
			return nil
		}
	}

	// Only the UID is needed, so read metadata only, and read it from the API
	// server rather than through the cache: a cached read would start a
	// ClusterClass informer that, without list and watch permission, never
	// syncs and leaves this reconcile waiting instead of failing.
	class := &metav1.PartialObjectMetadata{}
	class.SetGroupVersionKind(clusterv1.GroupVersion.WithKind("ClusterClass"))
	if err := r.apiReader().Get(ctx, classKey, class); err != nil {
		if apierrors.IsNotFound(err) {
			// The topology controller does not build a control plane without
			// its class, and Cluster API refuses to delete a class in use, so
			// this is transient. Retry on a later reconcile.
			log.Info("Not setting an owner on a ClusterClass template yet: the ClusterClass was not found",
				"kind", obj.GetKind(), "name", obj.GetName(), "clusterClass", classKey.String(), "cluster", cluster.Name)
			return nil
		}
		return fmt.Errorf("get ClusterClass %s for template owner reference: %w", classKey, err)
	}
	return r.ensureOwnerRef(ctx, obj, metav1.OwnerReference{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "ClusterClass",
		Name:       class.Name,
		UID:        class.UID,
	}, cluster)
}

// markClassTemplateForMove gives a template shared by a ClusterClass in another
// namespace clusterctl's move label, and removes this Cluster's owner reference
// from it.
func (r *KairosControlPlaneReconciler) markClassTemplateForMove(ctx context.Context, obj *unstructured.Unstructured, cluster *clusterv1.Cluster) error {
	original := obj.DeepCopy()

	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[clusterctlMoveLabel] = ""
	obj.SetLabels(labels)

	var kept []metav1.OwnerReference
	for _, o := range obj.GetOwnerReferences() {
		if o.Kind == "Cluster" && o.UID == cluster.UID && ownerGroup(o) == clusterv1.GroupVersion.Group {
			continue
		}
		kept = append(kept, o)
	}
	obj.SetOwnerReferences(kept)

	if _, had := original.GetLabels()[clusterctlMoveLabel]; had && len(kept) == len(original.GetOwnerReferences()) {
		return nil
	}
	if err := r.Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("mark %s %s/%s for clusterctl move: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	ctrllog.FromContext(ctx).Info("Template is shared by a ClusterClass in another namespace; labelled it for clusterctl move instead of setting an owner",
		"kind", obj.GetKind(), "name", obj.GetName(), "namespace", obj.GetNamespace(),
		"clusterClass", cluster.GetClassKey().String(), "cluster", cluster.Name)
	return nil
}

// ensureOwnerRef adds one non-controller owner reference to a template.
//
// The patch carries an optimistic lock. A JSON merge patch replaces the whole
// ownerReferences list, so without the lock two writers adding owners at the
// same time could drop one of them, which can leave a shared template with a
// single owner again.
func (r *KairosControlPlaneReconciler) ensureOwnerRef(ctx context.Context, obj *unstructured.Unstructured, desired metav1.OwnerReference, cluster *clusterv1.Cluster) error {
	if util.HasExactOwnerRef(obj.GetOwnerReferences(), desired) {
		return nil
	}
	original := obj.DeepCopy()
	obj.SetOwnerReferences(util.EnsureOwnerRef(obj.GetOwnerReferences(), desired))
	if err := r.Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("set %s owner reference on %s %s/%s: %w", desired.Kind, obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	ctrllog.FromContext(ctx).Info("Set owner reference on template so clusterctl move carries it",
		"kind", obj.GetKind(), "name", obj.GetName(), "namespace", obj.GetNamespace(),
		"ownerKind", desired.Kind, "owner", desired.Name, "cluster", cluster.Name)
	return nil
}

// ownerGroup returns the API group of an owner reference.
func ownerGroup(o metav1.OwnerReference) string {
	gv, err := schema.ParseGroupVersion(o.APIVersion)
	if err != nil {
		return ""
	}
	return gv.Group
}

// apiReader reads straight from the API server, falling back to the client
// when none was wired (unit tests).
func (r *KairosControlPlaneReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}
