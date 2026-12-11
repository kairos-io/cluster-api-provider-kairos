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

// A second source of control-plane member addresses, for the infrastructure
// providers that publish none (KD-98).
//
// ownMemberAddresses reads Machine.status.addresses, which is where Cluster API
// mirrors the InfraMachine's own status.addresses. That field is OPTIONAL in the
// v1beta2 contract and core Cluster API does not consume it:
//
//	"Infrastructure provider have the opportunity to surface machines addresses
//	 on the InfraMachine resource; this information won't be used by core
//	 Cluster API controller, but it is really useful for operator
//	 troubleshooting issues on machines."
//	 -- contracts/infra-machine.md, "InfraMachine: addresses"
//
// A conformant provider may therefore publish nothing, and providers whose
// nodes self-discover their own providerID do (Beskar7; the Kairos fleet
// provider when the node agent is too old to collect addresses). The k0s
// join-token path then has no address to match the apiserver's own
// EndpointSlice against, no join token is ever minted, and a 3-replica control
// plane stays at one member while the cluster reports Available.
//
// The fallback here reads the Node that a Machine's status.nodeRef names, in
// the workload cluster, and treats its InternalIPs as that Machine's
// addresses. It is deliberately narrow, because a Node's addresses are written
// by that node's own kubelet, while status.addresses is written by a
// management-cluster controller. ADR 0013's security analysis makes the
// Machine-address intersection the control that keeps a join token pointed at
// one of our own members -- the EndpointSlice cannot carry that weight on its
// own, because controllers other than kube-apiserver may write EndpointSlices
// in the default namespace. So every node-sourced address is:
//
//   - taken only from a Machine that has NO usable address of its own. The two
//     sources are never merged, and a provider-published address always wins.
//   - InternalIP only. ExternalIP routes off-network and is never the k0s
//     api.address our templates set; Hostname and the DNS types are names this
//     controller would then have to resolve itself.
//   - a global unicast IP, so loopback, link-local and multicast are out.
//   - backed by an exact providerID match between the Node and the Machine.
//     This is not an independent root of trust (on fleet the providerID is
//     asserted node-side), but it rules out a stale nodeRef and node-to-node
//     confusion for one field comparison.
//   - capped at one address per family per Machine, so the number of addresses
//     the controller will act on is never workload-controlled.
//   - dropped when any other Machine, by either source, reports the same
//     address: an address two Machines claim names no single member.
//
// Consumers must also treat a node-sourced address as less trusted at the point
// of use. liveK0sJoinServers ranks them after provider-sourced addresses, and
// the join-token path verifies the pinned cluster identity through the member
// itself before minting a token that names one (ADR 0013 "URL source", as
// amended).
//
// The etcd-leave path needs the same fallback and cannot have this one: it
// chooses a member to dial precisely when the control-plane endpoint may be
// unusable, and the only workload client available before a member is chosen is
// the endpoint client -- the circularity ADR 0014 exists to remove. Its source
// has to be recorded on the Machine ahead of time instead, as KD-91 did for the
// node name. That is deliberately not in this change.

import (
	"bytes"
	"context"
	"net"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// maxNodeAddressesPerMachine is how many addresses one Machine may contribute
// through its Node: one per address family. A Node lists an address per
// interface, and the controller dials and ranks what it is given, so the count
// must not be something the workload side can grow.
const maxNodeAddressesPerMachine = 2

// nodeMemberAddresses returns the canonical InternalIPs of the Nodes named by
// the nodeRefs of this control plane's Machines, for the Machines that publish
// no usable address of their own.
//
// provider is the set ownMemberAddresses returned, used both to decide which
// Machines need the fallback and to refuse an address that is already
// accounted for. Machines being deleted contribute nothing and, as in
// ownMemberAddresses, subtract: an address a leaving member also reports names
// a member on its way out.
//
// A Node that cannot be read is skipped, not an error. The fallback exists for
// the case where there is nothing to read in the first place, so a missing or
// unreadable Node leaves the caller exactly where it was.
func nodeMemberAddresses(ctx context.Context, wc client.Reader, machines []*clusterv1.Machine, provider map[string]bool) map[string]bool {
	// Count every claim first, by Machine, so an address two Machines report
	// can be dropped whichever source it came from.
	claims := map[string][]string{}
	claim := func(ip, machine string) {
		for _, held := range claims[ip] {
			if held == machine {
				return
			}
		}
		claims[ip] = append(claims[ip], machine)
	}
	for _, m := range machines {
		for _, a := range m.Status.Addresses {
			if ip := net.ParseIP(a.Address); ip != nil {
				claim(ip.String(), m.Name)
			}
		}
	}

	// Gather every acceptable address first, per Machine, and cap only at the
	// end. Capping before the filters below would let a Node that claims a
	// neighbour's lower address crowd out its own real one, which is the same
	// poisoning the uniqueness rule exists to stop.
	type candidate struct {
		machine  string
		ip       net.IP
		deleting bool
	}
	var cands []candidate
	leaving := map[string]bool{}
	for _, m := range machines {
		if !machineNeedsNodeAddresses(m, provider) {
			continue
		}
		for _, ip := range nodeAddressesFor(ctx, wc, m) {
			key := ip.String()
			claim(key, m.Name)
			cands = append(cands, candidate{machine: m.Name, ip: ip, deleting: !m.DeletionTimestamp.IsZero()})
			if !m.DeletionTimestamp.IsZero() {
				leaving[key] = true
			}
		}
	}

	perMachine := map[string][]net.IP{}
	for _, c := range cands {
		key := c.ip.String()
		// A provider-published address is never restated through a Node: the
		// provider's own value is the one in use, and a second claim on it
		// only makes the pair ambiguous. An address a leaving member also
		// reports names a member on its way out.
		if c.deleting || provider[key] || leaving[key] || len(claims[key]) != 1 {
			continue
		}
		perMachine[c.machine] = append(perMachine[c.machine], c.ip)
	}

	live := map[string]bool{}
	for _, ips := range perMachine {
		for _, ip := range capAddressesPerFamily(ips) {
			live[ip.String()] = true
		}
	}
	return live
}

// capAddressesPerFamily keeps the lowest address of each family, so one
// Machine contributes at most maxNodeAddressesPerMachine however many
// addresses its kubelet lists. The number of addresses this controller ranks
// and dials must not be something the workload side can grow.
func capAddressesPerFamily(ips []net.IP) []net.IP {
	var v4, v6 net.IP
	for _, ip := range ips {
		slot := &v6
		if ip.To4() != nil {
			slot = &v4
		}
		// Lowest wins, so the choice does not depend on the order the kubelet
		// happens to list its interfaces in.
		if *slot == nil || bytes.Compare(ip.To16(), (*slot).To16()) < 0 {
			*slot = ip
		}
	}
	out := make([]net.IP, 0, maxNodeAddressesPerMachine)
	for _, ip := range []net.IP{v4, v6} {
		if ip != nil {
			out = append(out, ip)
		}
	}
	return out
}

// machineNeedsNodeAddresses reports whether a Machine has no address of its own
// that a consumer could use, and so may contribute its Node's.
//
// "Usable" is what ownMemberAddresses keeps: an address that parses as an IP.
// A Machine whose status.addresses holds only a Hostname therefore still needs
// the fallback -- that is the shape the Kairos fleet provider publishes when
// the node agent reports no addresses (ADR 0008, as amended).
func machineNeedsNodeAddresses(m *clusterv1.Machine, provider map[string]bool) bool {
	if !m.Status.NodeRef.IsDefined() {
		return false
	}
	for _, a := range m.Status.Addresses {
		ip := net.ParseIP(a.Address)
		if ip == nil {
			continue
		}
		// An address of this Machine that survived into the provider set means
		// the provider published something usable. An address that was
		// subtracted there (a leaving member also reports it) is not a reason
		// to go looking for more.
		if provider[ip.String()] {
			return false
		}
	}
	return true
}

// nodeAddressesFor reads the Node named by m.Status.NodeRef and returns every
// InternalIP this controller will accept from it. The caller filters and then
// caps; see capAddressesPerFamily.
func nodeAddressesFor(ctx context.Context, wc client.Reader, m *clusterv1.Machine) []net.IP {
	node := &corev1.Node{}
	if err := wc.Get(ctx, types.NamespacedName{Name: m.Status.NodeRef.Name}, node); err != nil {
		// Skipped, not an error, whether the Node is absent or unreadable: the
		// caller is already in the "no address to use" case, and the reason it
		// reports says that both sources came up empty.
		return nil
	}
	// The Machine-to-Node binding Cluster API made is by providerID, but it
	// only sets a nodeRef while one is unset, so a nodeRef can outlive the
	// match. Re-check it here rather than trust the binding's age.
	if m.Spec.ProviderID == "" || node.Spec.ProviderID != m.Spec.ProviderID {
		return nil
	}

	var out []net.IP
	seen := map[string]bool{}
	for _, a := range node.Status.Addresses {
		if a.Type != corev1.NodeInternalIP {
			continue
		}
		ip := net.ParseIP(a.Address)
		if ip == nil || !ip.IsGlobalUnicast() || seen[ip.String()] {
			continue
		}
		seen[ip.String()] = true
		out = append(out, ip)
	}
	return out
}
