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

// The recorded member address (KD-98 PR-2, ADR 0014 as amended).
//
// leaveCandidateIPs picks the member the etcd-leave request is sent to from
// Machine.status.addresses. That field is optional in the Cluster API v1beta2
// contract, so on a provider that publishes none there is no candidate at all
// and every leave goes to the control-plane endpoint, which is the leaving
// member's own dying apiserver whenever it holds the VIP. That is the failure
// ADR 0014 exists to remove, reached by a route it did not consider.
//
// The join path (ADR 0013, as amended) reads the Node a Machine's nodeRef names
// at the moment it needs an address. This path cannot: it chooses a member to
// dial precisely when the endpoint may be unusable, and the only workload
// client available before a member is chosen is the endpoint client. So the
// address is recorded ahead of time instead, while the cluster is healthy, and
// the leave stays a pure function of management-cluster objects. That is KD-91's
// ruling for the node name, applied to the address.
//
// What makes the record trustworthy is not where the value came from but that
// it was proved before being written: a TLS handshake against the workload CA
// valid for that exact address, then a kube-system UID equal to the pin. Only
// the real cluster can produce both. The node's assertion is demoted from a
// standing input to a one-time hint for a verified probe.

import (
	"context"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

const (
	// memberAddressAnnotation records, on a control-plane Machine, the one
	// address the etcd leave may dial it at when the infrastructure provider
	// publishes none.
	//
	// Singular on purpose. A list would let one Machine's record subtract every
	// record-sourced candidate of a leave rather than at most one, which is the
	// difference between a degraded candidate set and a wedge.
	memberAddressAnnotation = "controlplane.cluster.x-k8s.io/member-address"

	// memberAddressRecheckInterval bounds how often the KCP probes to fill a
	// missing record. A probe that fails writes nothing, so without this the
	// attempt would repeat on every pass, and during a join the requeue is
	// seconds.
	memberAddressRecheckInterval = time.Minute

	// maxLeaveCandidates bounds how many member addresses one reconcile will
	// rank and dial. etcd tops out at seven voting members in practice, so this
	// is generous, and it keeps one reconcile's dial time bounded at
	// maxLeaveCandidates * memberRequestTimeout.
	//
	// It applies to the union of both sources, not only to the records:
	// Machine.status.addresses carries no maxItems in the Cluster API v1beta2
	// CRD, so the candidate list has always been unbounded (KD-99).
	maxLeaveCandidates = 12
)

// recordedMemberAddress returns the address recorded on m, or nil.
//
// Exactly one address, parsed strictly and required to be global unicast, so a
// hand-edited or stale annotation cannot widen what the controller will dial.
func recordedMemberAddress(m *clusterv1.Machine) net.IP {
	if m == nil {
		return nil
	}
	ip := net.ParseIP(m.Annotations[memberAddressAnnotation])
	if ip == nil || !ip.IsGlobalUnicast() {
		return nil
	}
	return ip
}

// reconcileMemberAddresses fills in the member-address record for the
// control-plane Machines that need one.
//
// It runs while the cluster is healthy and writes nothing during a leave, so
// that a leave in progress uses a record taken when there was a quorum to take
// it from. Called from reconcileMachines after the identity reconcile, because
// the probe compares against the pin that reconcile establishes.
//
// Errors are never fatal to the reconcile: a Machine whose record cannot be
// written keeps the behaviour it has today, which is a leave through the
// endpoint.
func (r *KairosControlPlaneReconciler) reconcileMemberAddresses(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine) {
	// A frozen control plane makes no outbound member connections, and an
	// unpinned one has nothing to verify an answer against. The gate in
	// reconcileMachines already holds here, but the step carries its own check
	// so it cannot be reordered into a hole.
	if err := errIfIdentityFrozen(kcp, "record control-plane member addresses"); err != nil {
		return
	}
	pin := kcp.Annotations[WorkloadClusterUIDAnnotation]
	if pin == "" {
		return
	}

	wanted := machinesWantingMemberAddress(machines)
	if len(wanted) == 0 {
		return
	}
	if !r.memberAddressRecheckDue(kcp) {
		return
	}

	// The Nodes are in the workload cluster, so this step reads through the
	// endpoint client. That is sound here and would not be at leave time: the
	// record is written while the cluster is healthy and a quorum answers,
	// which is exactly why the value is recorded ahead of time instead of being
	// looked up when a member has to be dialled (ADR 0014).
	wc, err := r.workloadClientFor(ctx, cluster)
	if err != nil {
		log.V(1).Info("Cannot reach the workload cluster to record member addresses", "reason", err.Error())
		return
	}

	// Every control-plane Machine of the Cluster, not just this KCP's own set:
	// an address another Machine already publishes or records must not be
	// claimed here, and a Machine outside the KCP's set is still one whose
	// address a leave may need (the KD-93 guard list, same reason).
	guard, gerr := r.leaveGuardMachines(ctx, kcp, cluster, machines)
	if gerr != nil {
		log.V(1).Info("Cannot read the cluster's control-plane Machines to record a member address", "reason", gerr.Error())
		return
	}
	taken := addressesTakenBy(guard)

	probed := false
	for _, m := range wanted {
		ip := candidateMemberAddress(ctx, wc, m)
		if ip == nil {
			continue
		}
		key := ip.String()
		if owner, ok := taken[key]; ok {
			// First claim does not win: refusing here is what makes "an
			// address two records claim is inert" safe, because a Machine that
			// boots holding a neighbour's address never owns it.
			r.memberAddressWarning(kcp, "MemberAddressAlreadyClaimed",
				"Not recording %s as the member address of control-plane Machine %s: control-plane Machine %s already reports it.",
				key, m.Name, owner)
			continue
		}

		probed = true
		if reason := r.verifyMemberAddress(ctx, log, kcp, cluster, key, pin); reason != "" {
			r.memberAddressWarning(kcp, "MemberAddressUnverified",
				"Not recording %s as the member address of control-plane Machine %s: %s.", key, m.Name, reason)
			continue
		}
		if err := r.annotateOnce(ctx, m, map[string]string{memberAddressAnnotation: key}); err != nil {
			log.V(1).Info("Could not record a member address; will retry", "machine", m.Name, "reason", err.Error())
			continue
		}
		// Claim it for the rest of this pass too, so two Machines whose Nodes
		// report the same address cannot both be written in one go.
		taken[key] = m.Name
		log.Info("Recorded the member address of a control-plane Machine", "machine", m.Name, "member", key)
	}
	if probed {
		r.markMemberAddressChecked(kcp)
	}
}

// machinesWantingMemberAddress returns the Machines that may be given a record,
// in a stable order.
//
// A Machine qualifies when it is not being deleted, has no record yet, has a
// NodeRef to read an address through, and publishes no address of its own that
// parses as an IP. The deletion rule is scoped to the Machine itself rather
// than to the whole control plane: the rollout is surge-first, so a new Machine
// becomes recordable at about the moment the next deletion is issued, and a
// control-plane-wide rule would make record coverage a race that is lost for
// the rest of the rollout. A mid-leave write can only ever add a candidate that
// has already proved it serves the pinned cluster, ranked last.
func machinesWantingMemberAddress(machines []*clusterv1.Machine) []*clusterv1.Machine {
	var out []*clusterv1.Machine
	for _, m := range machines {
		if !m.DeletionTimestamp.IsZero() || !m.Status.NodeRef.IsDefined() {
			continue
		}
		if recordedMemberAddress(m) != nil || machinePublishesAnIP(m) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// machinePublishesAnIP reports whether the infrastructure provider gave this
// Machine an address a consumer can use. A Hostname alone does not count: it is
// what the fleet provider publishes when the node agent reports no addresses,
// and nothing on these paths resolves names.
func machinePublishesAnIP(m *clusterv1.Machine) bool {
	for _, a := range m.Status.Addresses {
		if net.ParseIP(a.Address) != nil {
			return true
		}
	}
	return false
}

// addressesTakenBy maps every address the given Machines publish or record to
// the Machine reporting it. A Machine being deleted still holds its addresses
// here: its record must not be handed to a survivor while it is on its way out.
func addressesTakenBy(machines []*clusterv1.Machine) map[string]string {
	taken := map[string]string{}
	claim := func(ip net.IP, name string) {
		if ip == nil {
			return
		}
		if _, ok := taken[ip.String()]; !ok {
			taken[ip.String()] = name
		}
	}
	for _, m := range machines {
		for _, a := range m.Status.Addresses {
			claim(net.ParseIP(a.Address), m.Name)
		}
		claim(recordedMemberAddress(m), m.Name)
	}
	return taken
}

// candidateMemberAddress returns the one address this controller would record
// for m: the lowest acceptable InternalIP of the Node its nodeRef names.
//
// The constraints are the join path's, deliberately shared (see
// ha_member_addresses.go): InternalIP only, global unicast only, and an exact
// providerID match between the Node and the Machine.
func candidateMemberAddress(ctx context.Context, wc client.Reader, m *clusterv1.Machine) net.IP {
	ips := nodeAddressesFor(ctx, wc, m)
	for _, ip := range capAddressesPerFamily(ips) {
		// One address, and IPv4 sorts first out of capAddressesPerFamily, so
		// this takes the v4 address when the node has both. k0s advertises one
		// api.address, and a second family only doubles the dial budget.
		return ip
	}
	return nil
}

// verifyMemberAddress requires the apiserver at ip to prove it serves the
// pinned workload cluster before the address is recorded. It returns "" when
// the address may be recorded, or the reason it may not.
//
// The comparison is non-freezing, which is the property the whole source rests
// on: the workload side chooses which address this dials, and the ADR 0015
// freeze is clearable only by an operator, so a freezing comparison here would
// be a control-plane denial of service that any one node could summon.
func (r *KairosControlPlaneReconciler) verifyMemberAddress(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, ip, pin string) string {
	factory := r.MemberClientFactory
	if factory == nil {
		factory = r.defaultMemberClient
	}
	mc, err := factory(ctx, cluster, ip)
	if err != nil {
		return fmt.Sprintf("cannot build a client for it: %v", err)
	}
	uid, err := readWorkloadIdentity(ctx, mc, memberRequestTimeout)
	if err != nil {
		return fmt.Sprintf("it did not answer a verified identity read: %v", err)
	}
	if uid != pin {
		log.Info("An address offered for a member record reports another cluster; not recording it",
			"member", ip, "observed", displayUID(uid), "pinned", displayUID(pin))
		return fmt.Sprintf("it reports workload cluster %s, not the pinned %s", displayUID(uid), displayUID(pin))
	}
	return ""
}

func (r *KairosControlPlaneReconciler) memberAddressWarning(kcp *controlplanev1beta2.KairosControlPlane, reason, format string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(kcp, corev1.EventTypeWarning, reason, format, args...)
}

// memberAddressRecheckDue reports whether the last probe for a missing record
// is older than memberAddressRecheckInterval.
func (r *KairosControlPlaneReconciler) memberAddressRecheckDue(kcp *controlplanev1beta2.KairosControlPlane) bool {
	r.memberAddressMu.Lock()
	defer r.memberAddressMu.Unlock()
	at, ok := r.memberAddressCheckedAt[identityCheckKey(kcp)]
	return !ok || time.Since(at) >= memberAddressRecheckInterval
}

// markMemberAddressChecked records a probe of kcp now.
func (r *KairosControlPlaneReconciler) markMemberAddressChecked(kcp *controlplanev1beta2.KairosControlPlane) {
	r.memberAddressMu.Lock()
	defer r.memberAddressMu.Unlock()
	if r.memberAddressCheckedAt == nil {
		r.memberAddressCheckedAt = map[string]time.Time{}
	}
	r.memberAddressCheckedAt[identityCheckKey(kcp)] = time.Now()
}
