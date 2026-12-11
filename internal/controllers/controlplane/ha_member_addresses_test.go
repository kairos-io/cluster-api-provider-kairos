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
	"sort"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

// nodeRefMachine is a control-plane Machine that has registered a Node: a
// nodeRef and a providerID, and whatever status.addresses the provider
// published, which for the providers KD-98 is about is none.
func nodeRefMachine(name, node, providerID string, deleting bool, addrs ...string) *clusterv1.Machine {
	m := memberMachine(name, deleting, addrs...)
	m.Status.NodeRef = clusterv1.MachineNodeReference{Name: node}
	m.Spec.ProviderID = providerID
	return m
}

// workloadNode is a Node as the kubelet writes it, with addresses of the given
// types in the order supplied: "InternalIP=10.0.0.5", "Hostname=cp-0".
func workloadNode(name, providerID string, addrs ...string) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
	}
	for _, a := range addrs {
		typ, value := "InternalIP", a
		for i := 0; i < len(a); i++ {
			if a[i] == '=' {
				typ, value = a[:i], a[i+1:]
				break
			}
		}
		n.Status.Addresses = append(n.Status.Addresses,
			corev1.NodeAddress{Type: corev1.NodeAddressType(typ), Address: value})
	}
	return n
}

func TestNodeMemberAddresses(t *testing.T) {
	tests := []struct {
		name     string
		machines []*clusterv1.Machine
		nodes    []client.Object
		want     []string
	}{
		{
			name:     "a Machine that published no address contributes its Node's InternalIP",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)},
			nodes:    []client.Object{workloadNode("node-0", "beskar7://a", "InternalIP=172.16.56.42")},
			want:     []string{"172.16.56.42"},
		},
		{
			// The reason the bug exists at all: the fleet provider publishes a
			// Hostname and nothing else, which no consumer can parse as an IP.
			name:     "a Machine whose only address is a Hostname still gets the fallback",
			machines: []*clusterv1.Machine{withHostname(nodeRefMachine("cp-0", "node-0", "kairos-fleet://n1", false), "cp-0.lan")},
			nodes:    []client.Object{workloadNode("node-0", "kairos-fleet://n1", "InternalIP=10.0.0.5")},
			want:     []string{"10.0.0.5"},
		},
		{
			// Never merge: a provider that published something usable is the
			// authority on where its member is.
			name:     "a Machine that published an address contributes nothing",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "vsphere://a", false, "10.0.0.1")},
			nodes:    []client.Object{workloadNode("node-0", "vsphere://a", "InternalIP=192.0.2.9")},
		},
		{
			name:     "a providerID that does not match the Node is refused",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)},
			nodes:    []client.Object{workloadNode("node-0", "beskar7://someone-else", "InternalIP=10.0.0.5")},
		},
		{
			name:     "a Machine with no providerID is refused",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "", false)},
			nodes:    []client.Object{workloadNode("node-0", "", "InternalIP=10.0.0.5")},
		},
		{
			name:     "a Machine with no nodeRef has nothing to read",
			machines: []*clusterv1.Machine{memberMachine("cp-0", false)},
			nodes:    []client.Object{workloadNode("node-0", "beskar7://a", "InternalIP=10.0.0.5")},
		},
		{
			name:     "a Node that is gone is skipped, not an error",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)},
		},
		{
			name:     "only InternalIP counts",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)},
			nodes: []client.Object{workloadNode("node-0", "beskar7://a",
				"Hostname=cp-0", "ExternalIP=203.0.113.5", "InternalDNS=cp-0.internal", "InternalIP=10.0.0.5")},
			want: []string{"10.0.0.5"},
		},
		{
			name:     "loopback, link-local and unspecified are refused",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)},
			nodes: []client.Object{workloadNode("node-0", "beskar7://a",
				"InternalIP=127.0.0.1", "InternalIP=169.254.1.1", "InternalIP=0.0.0.0",
				"InternalIP=fe80::1", "InternalIP=not-an-ip")},
		},
		{
			name:     "at most one address per family, the lowest of each",
			machines: []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)},
			nodes: []client.Object{workloadNode("node-0", "beskar7://a",
				"InternalIP=10.0.0.9", "InternalIP=10.0.0.3", "InternalIP=10.0.0.7",
				"InternalIP=fd00::9", "InternalIP=fd00::3")},
			want: []string{"10.0.0.3", "fd00::3"},
		},
		{
			// A node can write its own Node status. One claiming a neighbour's
			// address must not make that pair ambiguous, nor silently become
			// the member the controller acts on.
			name: "an address two Machines' Nodes claim is dropped",
			machines: []*clusterv1.Machine{
				nodeRefMachine("cp-0", "node-0", "beskar7://a", false),
				nodeRefMachine("cp-1", "node-1", "beskar7://b", false),
			},
			nodes: []client.Object{
				workloadNode("node-0", "beskar7://a", "InternalIP=10.0.0.5"),
				workloadNode("node-1", "beskar7://b", "InternalIP=10.0.0.5"),
			},
		},
		{
			name: "a Node address that restates another Machine's published address is dropped",
			machines: []*clusterv1.Machine{
				memberMachine("cp-provider", false, "10.0.0.1"),
				nodeRefMachine("cp-0", "node-0", "beskar7://a", false),
			},
			nodes: []client.Object{workloadNode("node-0", "beskar7://a", "InternalIP=10.0.0.1", "InternalIP=10.0.0.5")},
			want:  []string{"10.0.0.5"},
		},
		{
			// Same rule ownMemberAddresses applies: a member on its way out may
			// still be listed, so its address is not a join or leave target.
			name: "a Machine being deleted subtracts its Node's address",
			machines: []*clusterv1.Machine{
				nodeRefMachine("cp-0", "node-0", "beskar7://a", false),
				nodeRefMachine("cp-old", "node-old", "beskar7://old", true),
			},
			nodes: []client.Object{
				workloadNode("node-0", "beskar7://a", "InternalIP=10.0.0.5"),
				workloadNode("node-old", "beskar7://old", "InternalIP=10.0.0.5"),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			wc := fake.NewClientBuilder().WithScheme(workloadTestScheme(g)).WithObjects(tc.nodes...).Build()
			got := nodeMemberAddresses(context.Background(), wc, tc.machines, ownMemberAddresses(tc.machines))

			keys := make([]string, 0, len(got))
			for k := range got {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			want := append([]string{}, tc.want...)
			sort.Strings(want)
			g.Expect(keys).To(Equal(want))
		})
	}
}

func withHostname(m *clusterv1.Machine, host string) *clusterv1.Machine {
	m.Status.Addresses = append(m.Status.Addresses,
		clusterv1.MachineAddress{Type: clusterv1.MachineHostName, Address: host})
	return m
}

// The reported bug: an HA control plane whose provider publishes no addresses
// never gets a join token, because the apiserver's own address matches no
// Machine. With the Node fallback the init member is found.
func TestLiveK0sJoinServers_NodeFallbackFindsTheInitMember(t *testing.T) {
	g := NewWithT(t)
	machines := []*clusterv1.Machine{nodeRefMachine("cp-0", "node-0", "beskar7://a", false)}
	objs := []client.Object{
		kubernetesSlice("kubernetes", discoveryv1.AddressTypeIPv4, epReady("172.16.56.42")),
		workloadNode("node-0", "beskar7://a", "InternalIP=172.16.56.42"),
	}
	wc := fake.NewClientBuilder().WithScheme(workloadTestScheme(g)).WithObjects(objs...).Build()

	got, err := liveK0sJoinServers(context.Background(), wc, machines)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(got.urls).To(Equal([]string{"https://172.16.56.42:9443"}))
	g.Expect(got.viaNode).To(HaveKey("https://172.16.56.42:9443"))
	g.Expect(got.nodeCount).To(Equal(1))
	g.Expect(got.providerCount).To(BeZero())
	g.Expect(got.unmatched).To(BeZero())
}

// Provenance is the ranking, so a node-sourced address can never outrank a
// provider-published one just by being lower.
func TestLiveK0sJoinServers_ProviderAddressesRankFirst(t *testing.T) {
	g := NewWithT(t)
	machines := []*clusterv1.Machine{
		memberMachine("cp-provider", false, "10.0.0.50"),
		nodeRefMachine("cp-node", "node-1", "beskar7://b", false),
	}
	objs := []client.Object{
		kubernetesSlice("kubernetes", discoveryv1.AddressTypeIPv4, epReady("10.0.0.50", "10.0.0.2")),
		workloadNode("node-1", "beskar7://b", "InternalIP=10.0.0.2"),
	}
	wc := fake.NewClientBuilder().WithScheme(workloadTestScheme(g)).WithObjects(objs...).Build()

	got, err := liveK0sJoinServers(context.Background(), wc, machines)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(got.urls).To(Equal([]string{"https://10.0.0.50:9443", "https://10.0.0.2:9443"}),
		"the provider-published address must be first even though it is the higher one")
	g.Expect(got.viaNode).ToNot(HaveKey("https://10.0.0.50:9443"))
	g.Expect(got.providerCount).To(Equal(1))
	g.Expect(got.nodeCount).To(Equal(1))
}

// A link-local address is not reachable from another node, so a join token
// must never name one. This closed a gap that predates the fallback.
func TestLiveK0sJoinServers_RejectsLinkLocal(t *testing.T) {
	g := NewWithT(t)
	machines := []*clusterv1.Machine{memberMachine("cp-0", false, "169.254.1.1", "10.0.0.6")}
	objs := []client.Object{kubernetesSlice("kubernetes", discoveryv1.AddressTypeIPv4,
		epReady("169.254.1.1", "10.0.0.6"))}
	wc := fake.NewClientBuilder().WithScheme(workloadTestScheme(g)).WithObjects(objs...).Build()

	got, err := liveK0sJoinServers(context.Background(), wc, machines)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(got.urls).To(Equal([]string{"https://10.0.0.6:9443"}))
}

// The addresses that matched nothing are named, so the hold reason is a
// diagnosis rather than a count.
func TestLiveK0sJoinServers_NamesUnmatchedAddresses(t *testing.T) {
	g := NewWithT(t)
	objs := []client.Object{kubernetesSlice("kubernetes", discoveryv1.AddressTypeIPv4,
		epReady("192.0.2.66", "192.0.2.4"))}
	wc := fake.NewClientBuilder().WithScheme(workloadTestScheme(g)).WithObjects(objs...).Build()

	got, err := liveK0sJoinServers(context.Background(), wc, []*clusterv1.Machine{memberMachine("cp-0", false)})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(got.urls).To(BeEmpty())
	g.Expect(got.unmatchedAddrs).To(Equal([]string{"192.0.2.4", "192.0.2.66"}))
}

func TestVerifyK0sJoinServerVia(t *testing.T) {
	const member = "https://10.0.0.5:9443"
	kubeSystem := func(uid string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metav1.NamespaceSystem, UID: types.UID(uid)}}
	}

	tests := []struct {
		name       string
		pin        string
		memberUID  string
		buildFails bool
		wantReason string
	}{
		{
			// Fail closed: the fallback is only available once there is
			// something to verify against.
			name:       "no pin yet",
			memberUID:  "cluster-a",
			wantReason: "the workload cluster identity is not pinned yet",
		},
		{
			name:      "the member serves the pinned cluster",
			pin:       "cluster-a",
			memberUID: "cluster-a",
		},
		{
			name:       "the member serves another cluster",
			pin:        "cluster-a",
			memberUID:  "cluster-b",
			wantReason: "reports workload cluster cluster-b, not the pinned cluster-a",
		},
		{
			// Nothing a workload apiserver returns is copied verbatim into a
			// log line or an Event message (ADR 0015).
			name:       "a malformed UID from the member is not echoed",
			pin:        "cluster-a",
			memberUID:  "not a uid <script>",
			wantReason: "reports workload cluster " + identityMalformed,
		},
		{
			name:       "the member cannot be reached",
			pin:        "cluster-a",
			buildFails: true,
			wantReason: "cannot reach the only live control-plane member",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			kcp := &controlplanev1beta2.KairosControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "kcp", Namespace: "default"},
			}
			if tc.pin != "" {
				kcp.Annotations = map[string]string{WorkloadClusterUIDAnnotation: tc.pin}
			}
			r := &KairosControlPlaneReconciler{
				MemberClientFactory: func(_ context.Context, _ *clusterv1.Cluster, ip string) (client.Client, error) {
					g.Expect(ip).To(Equal("10.0.0.5"), "the member must be dialled by its bare address")
					if tc.buildFails {
						return nil, context.DeadlineExceeded
					}
					return fake.NewClientBuilder().WithScheme(workloadTestScheme(g)).
						WithObjects(kubeSystem(tc.memberUID)).Build(), nil
				},
			}
			cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}

			reason := r.verifyK0sJoinServerVia(context.Background(), logr.Discard(), kcp, cluster, member)
			if tc.wantReason == "" {
				g.Expect(reason).To(BeEmpty())
			} else {
				g.Expect(reason).To(ContainSubstring(tc.wantReason))
			}
			// A mismatch must never freeze the control plane: the workload side
			// chooses which address this dials, and a freeze needs an operator.
			g.Expect(kcp.Annotations).ToNot(HaveKey(WorkloadClusterIdentityMismatchAnnotation))
		})
	}
}
