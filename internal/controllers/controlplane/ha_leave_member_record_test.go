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

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

// recordMachine is a control-plane Machine with a member-address record and no
// address of its own: the shape KD-98 is about.
func recordMachine(name, recorded string, deleting bool) *clusterv1.Machine {
	m := memberMachine(name, deleting)
	m.Status.NodeRef = clusterv1.MachineNodeReference{Name: name + "-node"}
	if recorded != "" {
		m.Annotations = map[string]string{memberAddressAnnotation: recorded}
	}
	return m
}

func TestRecordedMemberAddress(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  string
	}{
		{"an ordinary address", "10.0.0.5", "10.0.0.5"},
		{"canonicalised", "10.0.000.5", ""},
		{"IPv6", "fd00::5", "fd00::5"},
		{"absent", "", ""},
		{"not an IP", "cp-0.example.com", ""},
		// A hand-edited or stale annotation must not widen what is dialled.
		{"loopback", "127.0.0.1", ""},
		{"link-local", "169.254.1.1", ""},
		{"unspecified", "0.0.0.0", ""},
		{"a list is not one address", "10.0.0.5,10.0.0.6", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			got := recordedMemberAddress(recordMachine("cp-0", tc.value, false))
			if tc.want == "" {
				g.Expect(got).To(BeNil())
				return
			}
			g.Expect(got).ToNot(BeNil())
			g.Expect(got.String()).To(Equal(tc.want))
		})
	}
}

// The provenance rules. Each case is one of the asymmetries the ADR 0014
// amendment states, because each is what stops a node turning its own record
// into leverage over somebody else's leave.
func TestLeaveCandidateIPs_RecordProvenance(t *testing.T) {
	exclude := []string{"10.0.0.1"} // the endpoint / VIP

	for _, tc := range []struct {
		name     string
		target   *clusterv1.Machine
		machines []*clusterv1.Machine
		want     []leaveCandidate
	}{
		{
			// The whole point: with no published address anywhere, the record
			// gives the leave a member to dial instead of the endpoint.
			name:     "a record supplies a candidate",
			target:   recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{recordMachine("cp-1", "10.0.0.11", false)},
			want:     []leaveCandidate{{ip: "10.0.0.11", viaRecord: true}},
		},
		{
			// Provenance outranks the address, so a low record cannot jump the
			// queue ahead of a real published member.
			name:   "published addresses rank before records",
			target: recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{
				recordMachine("cp-1", "10.0.0.2", false),
				nodeMachine("cp-2", false, "10.0.0.50"),
			},
			want: []leaveCandidate{
				{ip: "10.0.0.50"},
				{ip: "10.0.0.2", viaRecord: true},
			},
		},
		{
			// The provider's value is the one in use; a record restating it adds
			// nothing and must not make the pair ambiguous.
			name:   "a record that restates a published address is discarded, not contested",
			target: recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{
				nodeMachine("cp-1", false, "10.0.0.50"),
				recordMachine("cp-2", "10.0.0.50", false),
			},
			want: []leaveCandidate{{ip: "10.0.0.50"}},
		},
		{
			// Inert, not subtractive: this is what stops one forged record
			// being a denial of service on another Machine's leave.
			name:   "an address two records claim is inert",
			target: recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{
				recordMachine("cp-1", "10.0.0.11", false),
				recordMachine("cp-2", "10.0.0.11", false),
			},
			want: []leaveCandidate{},
		},
		{
			// A record may subtract only from the record pool.
			name:   "a leaving Machine's record subtracts a record",
			target: recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{
				recordMachine("cp-1", "10.0.0.11", false),
				recordMachine("cp-old", "10.0.0.11", true),
			},
			want: []leaveCandidate{},
		},
		{
			// And never from the published pool. On CAPV, CAPM3 and CAPK a node
			// has no influence over the leave today, and that must not change.
			name:   "a leaving Machine's record never subtracts a published address",
			target: recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{
				nodeMachine("cp-1", false, "10.0.0.50"),
				recordMachine("cp-old", "10.0.0.50", true),
			},
			want: []leaveCandidate{{ip: "10.0.0.50"}},
		},
		{
			// R1d. Without the target's own address, a record-sourced candidate
			// cannot be told apart from the target itself, so the whole record
			// source is withheld and the leave falls back to the endpoint.
			name:     "no record source when the target's own address is unknown",
			target:   recordMachine("cp-0", "", true),
			machines: []*clusterv1.Machine{recordMachine("cp-1", "10.0.0.11", false)},
			want:     []leaveCandidate{},
		},
		{
			// A published target address is equal strength, so the records of
			// the others may be used.
			name:     "a published target address is enough to unlock the record source",
			target:   nodeMachine("cp-0", true, "10.0.0.10"),
			machines: []*clusterv1.Machine{recordMachine("cp-1", "10.0.0.11", false)},
			want:     []leaveCandidate{{ip: "10.0.0.11", viaRecord: true}},
		},
		{
			name:     "the target's own record is never a candidate",
			target:   recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{recordMachine("cp-1", "10.0.0.10", false)},
			want:     []leaveCandidate{},
		},
		{
			name:     "the endpoint and the VIP are excluded from records too",
			target:   recordMachine("cp-0", "10.0.0.10", true),
			machines: []*clusterv1.Machine{recordMachine("cp-1", "10.0.0.1", false)},
			want:     []leaveCandidate{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			machines := append([]*clusterv1.Machine{tc.target}, tc.machines...)
			g.Expect(leaveCandidateIPs(machines, tc.target, exclude...)).To(Equal(tc.want))
		})
	}
}

// The cap applies to the union, not only to the records: status.addresses has
// no maxItems in the CAPI CRD, so the list has always been unbounded (KD-99).
func TestLeaveCandidateIPs_CapsTheUnion(t *testing.T) {
	g := NewWithT(t)
	target := nodeMachine("cp-0", true, "10.0.0.10")
	machines := []*clusterv1.Machine{target}
	// One Machine publishing far more addresses than the cap.
	noisy := memberMachine("cp-noisy", false)
	for i := 0; i < maxLeaveCandidates+10; i++ {
		noisy.Status.Addresses = append(noisy.Status.Addresses,
			clusterv1.MachineAddress{Type: clusterv1.MachineInternalIP, Address: netAddr(i)})
	}
	noisy.Status.NodeRef = clusterv1.MachineNodeReference{Name: "noisy-node"}
	machines = append(machines, noisy)

	got := leaveCandidateIPs(machines, target)
	g.Expect(got).To(HaveLen(maxLeaveCandidates),
		"one reconcile must never dial more than the cap, whatever a Machine publishes")
}

func netAddr(i int) string {
	return "10.1." + itoa(i/256) + "." + itoa(i%256)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// machinesWantingMemberAddress decides who gets a record. The deletion rule is
// scoped to the Machine itself, not the control plane, so a surge rollout does
// not starve the record.
func TestMachinesWantingMemberAddress(t *testing.T) {
	g := NewWithT(t)

	wants := memberMachine("cp-wants", false)
	wants.Status.NodeRef = clusterv1.MachineNodeReference{Name: "n"}

	hostnameOnly := memberMachine("cp-hostname", false)
	hostnameOnly.Status.NodeRef = clusterv1.MachineNodeReference{Name: "n"}
	hostnameOnly.Status.Addresses = clusterv1.MachineAddresses{{Type: clusterv1.MachineHostName, Address: "cp.lan"}}

	deletingPeer := memberMachine("cp-peer-deleting", true)
	deletingPeer.Status.NodeRef = clusterv1.MachineNodeReference{Name: "n"}

	machines := []*clusterv1.Machine{
		wants,
		hostnameOnly,
		deletingPeer,
		nodeMachine("cp-published", false, "10.0.0.50"), // publishes an IP
		recordMachine("cp-has-record", "10.0.0.60", false),
		memberMachine("cp-no-noderef", false), // nothing to read through
	}

	var names []string
	for _, m := range machinesWantingMemberAddress(machines) {
		names = append(names, m.Name)
	}
	g.Expect(names).To(Equal([]string{"cp-hostname", "cp-wants"}),
		"a Hostname-only Machine still needs a record; a deleting one, one with an IP, "+
			"one with a record and one without a NodeRef do not")
}

// Write-time uniqueness (R6). First claim does not win: a Machine that boots
// holding a neighbour's address must never own it in the record namespace.
func TestReconcileMemberAddresses_RefusesAnAddressAnotherMachineReports(t *testing.T) {
	g := NewWithT(t)

	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "kcp",
			Namespace:   "default",
			Annotations: map[string]string{WorkloadClusterUIDAnnotation: "cluster-a"},
		},
	}
	// cp-1 publishes 10.0.0.50; cp-0's Node claims the same address.
	cp0 := memberMachine("cp-0", false)
	cp0.Namespace = "default"
	cp0.Status.NodeRef = clusterv1.MachineNodeReference{Name: "node-0"}
	cp0.Spec.ProviderID = "beskar7://a"
	cp1 := nodeMachine("cp-1", false, "10.0.0.50")
	cp1.Namespace = "default"

	node0 := workloadNodeForRecord("node-0", "beskar7://a", "10.0.0.50")

	scheme := recordTestScheme(g)
	mgmt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(kcp, cp0, cp1).Build()
	wl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node0).Build()
	rec := record.NewFakeRecorder(10)

	// The Node lives in the workload cluster, so the record step reads it
	// through WorkloadClientFactory. The member probe that follows would also
	// succeed here, which is what makes this case meaningful: the write is
	// refused on the uniqueness rule, not for want of a reachable address.
	wl = fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(node0, kubeSystemNS("cluster-a")).Build()
	r := &KairosControlPlaneReconciler{
		Client: mgmt, Scheme: scheme, Recorder: rec,
		WorkloadClientFactory: func(context.Context, *clusterv1.Cluster) (client.Client, error) {
			return wl, nil
		},
		MemberClientFactory: func(context.Context, *clusterv1.Cluster, string) (client.Client, error) {
			return wl, nil
		},
	}
	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}
	r.reconcileMemberAddresses(context.Background(), logr.Discard(), kcp, cluster, []*clusterv1.Machine{cp0, cp1})

	got := &clusterv1.Machine{}
	g.Expect(mgmt.Get(context.Background(), types.NamespacedName{Name: "cp-0", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.Annotations).ToNot(HaveKey(memberAddressAnnotation),
		"an address another control-plane Machine already reports must not be recorded")
}

func workloadNodeForRecord(name, providerID, internalIP string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: internalIP},
		}},
	}
}

func recordTestScheme(g *WithT) *runtime.Scheme {
	s := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(s)).To(Succeed())
	g.Expect(clusterv1.AddToScheme(s)).To(Succeed())
	g.Expect(controlplanev1beta2.AddToScheme(s)).To(Succeed())
	return s
}

func kubeSystemNS(uid string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem, UID: types.UID(uid)}}
}

// The ordinary path, so the refusal case above is known to be a refusal and
// not a vacuous pass: a Machine with no published address gets its Node's
// InternalIP recorded, once the member at it proves it serves the pinned
// cluster.
func TestReconcileMemberAddresses_RecordsAVerifiedAddress(t *testing.T) {
	g := NewWithT(t)

	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kcp", Namespace: "default",
			Annotations: map[string]string{WorkloadClusterUIDAnnotation: "cluster-a"},
		},
	}
	cp0 := memberMachine("cp-0", false)
	cp0.Namespace = "default"
	cp0.Status.NodeRef = clusterv1.MachineNodeReference{Name: "node-0"}
	cp0.Spec.ProviderID = "beskar7://a"

	scheme := recordTestScheme(g)
	mgmt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(kcp, cp0).Build()
	wl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(workloadNodeForRecord("node-0", "beskar7://a", "172.16.56.42"), kubeSystemNS("cluster-a")).Build()

	r := &KairosControlPlaneReconciler{
		Client: mgmt, Scheme: scheme, Recorder: record.NewFakeRecorder(10),
		WorkloadClientFactory: func(context.Context, *clusterv1.Cluster) (client.Client, error) { return wl, nil },
		MemberClientFactory: func(context.Context, *clusterv1.Cluster, string) (client.Client, error) {
			return wl, nil
		},
	}
	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}
	r.reconcileMemberAddresses(context.Background(), logr.Discard(), kcp, cluster, []*clusterv1.Machine{cp0})

	got := &clusterv1.Machine{}
	g.Expect(mgmt.Get(context.Background(), types.NamespacedName{Name: "cp-0", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.Annotations).To(HaveKeyWithValue(memberAddressAnnotation, "172.16.56.42"))
}

// An address that reports another cluster is not recorded, and the control
// plane is NOT frozen: the node chose which address was offered, and only an
// operator can clear a freeze.
func TestReconcileMemberAddresses_RefusesAnotherClusterWithoutFreezing(t *testing.T) {
	g := NewWithT(t)

	kcp := &controlplanev1beta2.KairosControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kcp", Namespace: "default",
			Annotations: map[string]string{WorkloadClusterUIDAnnotation: "cluster-a"},
		},
	}
	cp0 := memberMachine("cp-0", false)
	cp0.Namespace = "default"
	cp0.Status.NodeRef = clusterv1.MachineNodeReference{Name: "node-0"}
	cp0.Spec.ProviderID = "beskar7://a"

	scheme := recordTestScheme(g)
	mgmt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(kcp, cp0).Build()
	// The Node read succeeds; the member answers for a different cluster.
	wlNodes := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(workloadNodeForRecord("node-0", "beskar7://a", "172.16.56.42"), kubeSystemNS("cluster-a")).Build()
	rogue := fake.NewClientBuilder().WithScheme(scheme).WithObjects(kubeSystemNS("cluster-b")).Build()

	r := &KairosControlPlaneReconciler{
		Client: mgmt, Scheme: scheme, Recorder: record.NewFakeRecorder(10),
		WorkloadClientFactory: func(context.Context, *clusterv1.Cluster) (client.Client, error) { return wlNodes, nil },
		MemberClientFactory: func(context.Context, *clusterv1.Cluster, string) (client.Client, error) {
			return rogue, nil
		},
	}
	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}
	r.reconcileMemberAddresses(context.Background(), logr.Discard(), kcp, cluster, []*clusterv1.Machine{cp0})

	got := &clusterv1.Machine{}
	g.Expect(mgmt.Get(context.Background(), types.NamespacedName{Name: "cp-0", Namespace: "default"}, got)).To(Succeed())
	g.Expect(got.Annotations).ToNot(HaveKey(memberAddressAnnotation))

	fresh := &controlplanev1beta2.KairosControlPlane{}
	g.Expect(mgmt.Get(context.Background(), types.NamespacedName{Name: "kcp", Namespace: "default"}, fresh)).To(Succeed())
	g.Expect(fresh.Annotations).ToNot(HaveKey(WorkloadClusterIdentityMismatchAnnotation),
		"an address a node offered must never be able to freeze the control plane")
}
