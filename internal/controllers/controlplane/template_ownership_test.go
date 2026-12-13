package controlplane

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bootstrapv1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/bootstrap/v1beta2"
	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

// ownerTestCluster is the Cluster every template below should end up owned by.
func ownerTestCluster() *clusterv1.Cluster {
	return &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "owned-cluster", Namespace: "default", UID: types.UID("cluster-uid-1")},
	}
}

func ownerTestKCP() *controlplanev1beta2.KairosControlPlane {
	return &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "owned-kcp",
			Namespace: "default",
			Labels:    map[string]string{clusterv1.ClusterNameLabel: "owned-cluster"},
		},
		Spec: controlplanev1beta2.KairosControlPlaneSpec{
			Replicas: ptr.To(int32(1)),
			Version:  "v1.30.0+k0s.0",
			MachineTemplate: controlplanev1beta2.KairosControlPlaneMachineTemplate{
				InfrastructureRef: corev1.ObjectReference{
					APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
					Kind:       "DockerMachineTemplate",
					Name:       "infra-tmpl",
					Namespace:  "default",
				},
			},
			KairosConfigTemplate: controlplanev1beta2.KairosConfigTemplateReference{Name: "config-tmpl"},
		},
	}
}

func infraTemplateObj(owners ...metav1.OwnerReference) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("infrastructure.cluster.x-k8s.io/v1beta1")
	u.SetKind("DockerMachineTemplate")
	u.SetName("infra-tmpl")
	u.SetNamespace("default")
	if len(owners) > 0 {
		u.SetOwnerReferences(owners)
	}
	return u
}

// clusterctl move carries an object only if it is linked to the Cluster through
// an OwnerReference chain. A real move between two management clusters left both
// templates behind and the moved control plane referenced objects that did not
// exist on the target.
func TestReconcileTemplateOwnerRefs_AddsClusterOwnerToBothTemplates(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "config-tmpl", Namespace: "default"},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl, infraTemplateObj()).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	gotInfra := infraTemplateObj()
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(gotInfra), gotInfra)).To(Succeed())
	g.Expect(gotInfra.GetOwnerReferences()).To(HaveLen(1))
	g.Expect(gotInfra.GetOwnerReferences()[0].Kind).To(Equal("Cluster"))
	g.Expect(gotInfra.GetOwnerReferences()[0].Name).To(Equal("owned-cluster"))
	g.Expect(gotInfra.GetOwnerReferences()[0].UID).To(Equal(types.UID("cluster-uid-1")))
	g.Expect(gotInfra.GetOwnerReferences()[0].Controller).To(BeNil(),
		"a template is shared by design; an exclusive controller reference would make a second referrer fail")

	gotCfg := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, gotCfg)).To(Succeed())
	g.Expect(gotCfg.GetOwnerReferences()).To(HaveLen(1),
		"the bootstrap template carries only a name, so its group/kind must be defaulted and it must be owned too")
	g.Expect(gotCfg.GetOwnerReferences()[0].Name).To(Equal("owned-cluster"))
}

// Kubernetes collects an object only once every owner is gone, so a template
// shared between clusters must accumulate owners rather than have one replace
// another. This is why the reference is an ordinary owner ref.
func TestReconcileTemplateOwnerRefs_SharedTemplateAccumulatesOwners(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	first := metav1.OwnerReference{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       "other-cluster",
		UID:        types.UID("cluster-uid-0"),
	}
	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	kcp.Spec.KairosConfigTemplate.Name = ""

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, infraTemplateObj(first)).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := infraTemplateObj()
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(got), got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(HaveLen(2),
		"the existing owner must survive: a template shared by two clusters must not be collected when the first is deleted")
	names := []string{got.GetOwnerReferences()[0].Name, got.GetOwnerReferences()[1].Name}
	g.Expect(names).To(ConsistOf("other-cluster", "owned-cluster"))
}

// Running twice must not duplicate the reference.
func TestReconcileTemplateOwnerRefs_IsIdempotent(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	kcp.Spec.KairosConfigTemplate.Name = ""

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, infraTemplateObj()).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	for range 3 {
		g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())
	}

	got := infraTemplateObj()
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(got), got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(HaveLen(1))
}

// A missing template is the clone path's error to report, with far better
// context than this helper could give. It must not fail the reconcile here.
func TestReconcileTemplateOwnerRefs_ToleratesMissingTemplate(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, kcp).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())
}

// A template whose CRD is not installed is absent in a second, distinct way:
// the REST mapper refuses the request before it reaches the API server, and
// that error is NOT a NotFound. This is the ordinary state of a cluster where
// the infrastructure provider has not been installed yet, and it must be
// tolerated exactly like a missing object.
//
// The fake client cannot reproduce it -- it resolves unstructured kinds
// permissively and answers NotFound -- so the error is injected. Shipping
// without this test cost a full envtest run: twelve control-plane tests failed
// because the suite deliberately does not install the CAPD CRDs, every Get on
// DockerMachineTemplate came back NoKindMatch, and the reconcile aborted before
// it created any Machine.
func TestReconcileTemplateOwnerRefs_ToleratesKindNotServed(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "config-tmpl", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				gvk := obj.GetObjectKind().GroupVersionKind()
				if gvk.Kind == "DockerMachineTemplate" {
					// What a real API server's REST mapper returns when the
					// CAPD CRDs are not installed.
					return &meta.NoKindMatchError{
						GroupKind:        gvk.GroupKind(),
						SearchedVersions: []string{gvk.Version},
					}
				}
				// This provider's own kinds are served; leave them alone so the
				// test isolates the uninstalled-infrastructure case.
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed(),
		"an uninstalled infrastructure provider must not abort the whole reconcile")

	gotCfg := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, gotCfg)).To(Succeed())
	g.Expect(gotCfg.GetOwnerReferences()).To(HaveLen(1),
		"one unserved kind must not stop the templates that are served from being owned")
}

// Any other API error is a real failure and must surface, so a broken owner
// reference cannot silently let `clusterctl move` regress.
func TestReconcileTemplateOwnerRefs_PropagatesRealErrors(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, infraTemplateObj()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == "DockerMachineTemplate" {
					return apierrors.NewForbidden(
						schema.GroupResource{Group: "infrastructure.cluster.x-k8s.io", Resource: "dockermachinetemplates"},
						"infra-tmpl", errors.New("nope"))
				}
				return nil
			},
		}).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	err := r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "the cause must stay unwrappable for callers")
	g.Expect(err.Error()).To(ContainSubstring("infra-tmpl"), "the message must name the template that failed")
}

// The same field can name a concrete InfraMachine rather than a template; that
// object is owned by its Machine, not the Cluster, so it must be left alone.
func TestReconcileTemplateOwnerRefs_IgnoresNonTemplateKinds(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := ownerTestCluster(), ownerTestKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef.Kind = "DockerMachine"
	kcp.Spec.MachineTemplate.InfrastructureRef.Name = "a-machine"
	kcp.Spec.KairosConfigTemplate.Name = ""

	machine := &unstructured.Unstructured{}
	machine.SetAPIVersion("infrastructure.cluster.x-k8s.io/v1beta1")
	machine.SetKind("DockerMachine")
	machine.SetName("a-machine")
	machine.SetNamespace("default")

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, kcp, machine).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := machine.DeepCopy()
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(got), got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(BeEmpty(), "a concrete InfraMachine is owned by its Machine, not the Cluster")
}

// topologyTestCluster is a Cluster built from the ClusterClass "the-class".
func topologyTestCluster() *clusterv1.Cluster {
	c := ownerTestCluster()
	c.Spec.Topology = clusterv1.Topology{
		ClassRef: clusterv1.ClusterClassRef{Name: "the-class"},
		Version:  "v1.30.0+k0s.0",
	}
	return c
}

func testClusterClass(namespace string) *clusterv1.ClusterClass {
	return &clusterv1.ClusterClass{
		ObjectMeta: metav1.ObjectMeta{Name: "the-class", Namespace: namespace, UID: types.UID("class-uid-1")},
	}
}

// kairos-io/kairos#6336: the KairosConfigTemplate named inside a
// KairosControlPlaneTemplate is not cloned per Cluster, so every Cluster of the
// class uses the same object. If the first Cluster owned it, it would be its only
// owner and deleting that Cluster would delete the template for every later
// Cluster of the class. The ClusterClass must own it instead, and the Cluster
// must not.
func TestReconcileTemplateOwnerRefs_TopologySharedTemplateOwnedByClusterClass(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "config-tmpl", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl, testClusterClass("default")).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(HaveLen(1), "the Cluster must not be an owner: it would be the only one")
	owner := got.GetOwnerReferences()[0]
	g.Expect(owner.Kind).To(Equal("ClusterClass"))
	g.Expect(owner.APIVersion).To(Equal(clusterv1.GroupVersion.String()))
	g.Expect(owner.Name).To(Equal("the-class"))
	g.Expect(owner.UID).To(Equal(types.UID("class-uid-1")))
	g.Expect(owner.Controller).To(BeNil())
}

// A template the topology controller cloned for this Cluster belongs to this
// Cluster alone, so the Cluster stays its owner.
func TestReconcileTemplateOwnerRefs_TopologyClonedTemplateOwnedByCluster(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.KairosConfigTemplate.Name = ""
	clone := infraTemplateObj()
	clone.SetLabels(map[string]string{clusterv1.ClusterTopologyOwnedLabel: "", clusterv1.ClusterNameLabel: "owned-cluster"})

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, clone, testClusterClass("default")).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := infraTemplateObj()
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(got), got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(HaveLen(1))
	g.Expect(got.GetOwnerReferences()[0].Kind).To(Equal("Cluster"))
	g.Expect(got.GetOwnerReferences()[0].Name).To(Equal("owned-cluster"))
}

// A template that v0.3.1 and earlier already gave the Cluster as its only owner
// must gain the ClusterClass as a second owner, so it survives the Cluster's
// deletion after an upgrade without anyone patching it by hand.
func TestReconcileTemplateOwnerRefs_TopologyAddsClassOwnerToExistingClusterOwner(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: "config-tmpl", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster",
				Name: cluster.Name, UID: cluster.UID,
			}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl, testClusterClass("default")).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, got)).To(Succeed())
	kinds := []string{}
	for _, o := range got.GetOwnerReferences() {
		kinds = append(kinds, o.Kind)
	}
	g.Expect(kinds).To(ConsistOf("Cluster", "ClusterClass"))
}

// A ClusterClass that is not found yet gives the template no owner on this
// reconcile, rather than the Cluster, which would bring the deletion bug back.
func TestReconcileTemplateOwnerRefs_TopologyClassNotFoundSetsNoOwner(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "config-tmpl", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, kcp, configTmpl).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(BeEmpty())
}

// A ClusterClass in another namespace cannot own a template here: Kubernetes
// treats a cross-namespace owner reference as absent. The template gets
// clusterctl's move label so move still carries it, and the owner reference an
// earlier version gave this Cluster is removed so deleting the Cluster no
// longer deletes it. Owners that are not this Cluster are kept.
func TestReconcileTemplateOwnerRefs_TopologyClassInOtherNamespaceLabelsForMove(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	cluster.Spec.Topology.ClassRef.Namespace = "elsewhere"
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	other := metav1.OwnerReference{
		APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster",
		Name: "other-cluster", UID: types.UID("cluster-uid-0"),
	}
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: "config-tmpl", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{other, {
				APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster",
				Name: cluster.Name, UID: cluster.UID,
			}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl, testClusterClass("elsewhere")).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	for range 2 {
		g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())
	}

	got := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.GetLabels()).To(HaveKey(clusterctlMoveLabel))
	g.Expect(got.GetOwnerReferences()).To(ConsistOf(other))
}

// A template carrying the topology-owned label of another Cluster, for example
// one a class author copied from a clone with `kubectl get -o yaml`, is not this
// Cluster's clone and must be owned by the ClusterClass.
func TestReconcileTemplateOwnerRefs_TopologyLabelOfAnotherClusterIsShared(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: "config-tmpl", Namespace: "default",
			Labels: map[string]string{clusterv1.ClusterTopologyOwnedLabel: "", clusterv1.ClusterNameLabel: "copied-from"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl, testClusterClass("default")).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := &bootstrapv1beta2.KairosConfigTemplate{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "config-tmpl", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(HaveLen(1))
	g.Expect(got.GetOwnerReferences()[0].Kind).To(Equal("ClusterClass"))
}

// An infrastructure template named inside the KairosControlPlaneTemplate (a
// class without machineInfrastructure) is shared the same way and must be owned
// by the ClusterClass too.
func TestReconcileTemplateOwnerRefs_TopologyUnclonedInfraTemplateOwnedByClass(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.KairosConfigTemplate.Name = ""
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, infraTemplateObj(), testClusterClass("default")).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())

	got := infraTemplateObj()
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(got), got)).To(Succeed())
	g.Expect(got.GetOwnerReferences()).To(HaveLen(1))
	g.Expect(got.GetOwnerReferences()[0].Kind).To(Equal("ClusterClass"))
}

// Once the template is owned by the ClusterClass, a reconcile neither reads the
// class again nor patches the template. Likewise a clone that already carries
// the Cluster owner the topology controller gave it is not patched.
func TestReconcileTemplateOwnerRefs_TopologySteadyStateDoesNoWork(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: "config-tmpl", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: clusterv1.GroupVersion.String(), Kind: "ClusterClass",
				Name: "the-class", UID: types.UID("class-uid-1"),
			}},
		},
	}
	clone := infraTemplateObj(metav1.OwnerReference{
		APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster",
		Name: cluster.Name, UID: cluster.UID,
	})
	clone.SetLabels(map[string]string{clusterv1.ClusterTopologyOwnedLabel: "", clusterv1.ClusterNameLabel: "owned-cluster"})

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl, clone).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == "ClusterClass" {
					return errors.New("the ClusterClass must not be read once it owns the template")
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return errors.New("unexpected patch of " + obj.GetName())
			},
		}).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	g.Expect(r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)).To(Succeed())
}

// Any other error reading the ClusterClass is a real failure and must surface.
func TestReconcileTemplateOwnerRefs_TopologyPropagatesClassErrors(t *testing.T) {
	g := NewWithT(t)
	scheme := newKCPTestScheme(t)

	cluster, kcp := topologyTestCluster(), ownerTestKCP()
	kcp.Spec.MachineTemplate.InfrastructureRef = corev1.ObjectReference{}
	configTmpl := &bootstrapv1beta2.KairosConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "config-tmpl", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(cluster, kcp, configTmpl).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == "ClusterClass" {
					return apierrors.NewForbidden(
						schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "clusterclasses"},
						key.Name, errors.New("nope"))
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &KairosControlPlaneReconciler{Client: c, Scheme: scheme}

	err := r.reconcileTemplateOwnerRefs(context.Background(), kcp, cluster)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsForbidden(err)).To(BeTrue())
}
