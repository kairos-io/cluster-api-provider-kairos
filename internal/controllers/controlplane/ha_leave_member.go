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

// The etcd-leave traffic goes to one named member that is staying (ADR 0014).
//
// The control-plane endpoint is the wrong path for it. When the member being
// removed holds the kube-vip VIP, the endpoint is that member's own apiserver,
// and that apiserver loses its etcd backend during the leave. Every read the
// KCP sent through the endpoint then hung, and the leave never finished.
//
// So the KCP reads and writes the leave ConfigMap through the apiserver of a
// member it is keeping, addressed by an IP from that member's Machine. It
// tries the members one at a time, each with a short timeout, and uses the
// first one that answers for the rest of the reconcile. The endpoint client
// is the last resort, for when no member is reachable directly: on CAPK, for
// example, Machines report pod IPs, which are not in the apiserver's
// certificate.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
)

const (
	// k0sAPIServerPort is the port of the kube-apiserver on every k0s
	// controller.
	k0sAPIServerPort = "6443"

	// memberRequestTimeout bounds each request to a single member. A member
	// that does not answer within it is skipped for the next one.
	memberRequestTimeout = 5 * time.Second

	// leaveViaEndpoint names the endpoint client in logs.
	leaveViaEndpoint = "endpoint"
)

// leaveConfigMapKey names the workload-cluster ConfigMap of the handshake.
var leaveConfigMapKey = types.NamespacedName{Namespace: etcdLeaveConfigMapNamespace, Name: etcdLeaveConfigMapName}

// defaultMemberClient builds a client for the kube-apiserver of the member at
// ip. It is used when the reconciler's MemberClientFactory seam is not
// overridden (tests inject a fake).
func (r *KairosControlPlaneReconciler) defaultMemberClient(ctx context.Context, cluster *clusterv1.Cluster, ip string) (client.Client, error) {
	base, err := r.workloadRESTConfig(ctx, cluster)
	if err != nil {
		return nil, err
	}
	restCfg, err := memberRESTConfig(base, ip)
	if err != nil {
		return nil, err
	}
	wc, err := newWorkloadClient(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build workload client for member %s of cluster %s/%s: %w", ip, cluster.Namespace, cluster.Name, err)
	}
	return wc, nil
}

// memberRESTConfig points a copy of the workload rest.Config at the
// apiserver of the member at ip, on k0sAPIServerPort. It keeps the
// kubeconfig's cluster CA and credential. The server certificate must be
// signed by that CA and valid for ip itself (k0s puts the node's own
// addresses in it): any ServerName override is cleared so the IP is what is
// checked, and verification is never skipped. Every request is bounded by
// memberRequestTimeout.
func memberRESTConfig(base *rest.Config, ip string) (*rest.Config, error) {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return nil, fmt.Errorf("member address %q is not an IP address", ip)
	}
	cfg := rest.CopyConfig(base)
	cfg.Host = "https://" + net.JoinHostPort(parsed.String(), k0sAPIServerPort)
	cfg.Timeout = memberRequestTimeout
	cfg.ServerName = ""
	cfg.Insecure = false
	return cfg, nil
}

// leaveCandidate is one member address the etcd-leave traffic may go to, with
// where the KCP learned it from.
//
// viaRecord marks an address that came from the member-address record rather
// than from Machine.status.addresses. The record's value was proved before it
// was written, but the node chose which address was offered, so every identity
// comparison on such an address is non-freezing: see the ADR 0014 amendment,
// and connectVerified / observeWorkloadIdentity for the two places it matters.
type leaveCandidate struct {
	ip        string
	viaRecord bool
}

// leaveCandidateIPs returns the member addresses the etcd-leave traffic for
// target may go to, in the order they are tried.
//
// An address qualifies when exactly one Machine in machines reports it, that
// Machine is neither target nor being deleted, and no Machine being deleted
// also reports it (ownMemberAddresses, ADR 0013). It must be a global unicast
// IP, and it must not be one of exclude: the control-plane endpoint host, which
// the member holding the VIP may also report. Addresses of Machines that have a
// Node come first; each group is sorted by address.
//
// A Machine reports an address either by publishing it in status.addresses or,
// when the infrastructure provider published none, through the member-address
// record (KD-98 PR-2, ADR 0014 as amended). The two are not interchangeable,
// and the asymmetries below are the decision rather than implementation
// detail:
//
//   - A provider-published address is never record-sourced, and a record
//     claiming one is discarded. The provider's value is the one in use.
//   - An address two records claim is INERT: neither a candidate nor a
//     subtractor. Making it subtract is what would turn one forged record into
//     a denial of service on another Machine's leave.
//   - A record never removes a provider-published candidate. On CAPV, CAPM3 and
//     CAPK a node has no influence over the leave at all today, and that must
//     not change.
//   - Record-sourced addresses rank after every provider-published one, so a
//     low recorded address cannot outrank a real member.
//   - The record source is used only when target's own address is known from a
//     source of at least equal strength. Otherwise a staying Machine whose
//     record named target's address would aim the leave at the member that is
//     leaving, with nothing to contest it.
//
// The result is capped at maxLeaveCandidates. The identity check consults the
// same list, so the cap can never hide a path the leave would still dial.
func leaveCandidateIPs(machines []*clusterv1.Machine, target *clusterv1.Machine, exclude ...string) []leaveCandidate {
	ours := ownMemberAddresses(machines)
	skip := map[string]bool{}
	for _, h := range exclude {
		if ip := net.ParseIP(h); ip != nil {
			skip[ip.String()] = true
		}
	}
	for _, a := range target.Status.Addresses {
		if ip := net.ParseIP(a.Address); ip != nil {
			skip[ip.String()] = true
		}
	}

	// Every address any Machine publishes, so a record that restates one can be
	// discarded, and so "provider wins" does not depend on iteration order.
	published := map[string]bool{}
	for _, m := range machines {
		for _, a := range m.Status.Addresses {
			if ip := net.ParseIP(a.Address); ip != nil {
				published[ip.String()] = true
			}
		}
	}

	// Record-sourced addresses, counted so a contested one can be made inert,
	// and with the leaving Machines' records collected separately: a record
	// subtracts only from the record pool.
	recordedBy := map[string]int{}
	recordLeaving := map[string]bool{}
	for _, m := range machines {
		ip := recordedMemberAddress(m)
		if ip == nil || published[ip.String()] {
			continue
		}
		key := ip.String()
		recordedBy[key]++
		if !m.DeletionTimestamp.IsZero() {
			recordLeaving[key] = true
		}
	}

	// R1d: without the target's own address, a record-sourced candidate cannot
	// be told apart from the target itself, so the record source is not used.
	targetKnown := machinePublishesAnIP(target) || recordedMemberAddress(target) != nil
	if ip := recordedMemberAddress(target); ip != nil {
		skip[ip.String()] = true
	}

	type candidate struct {
		ip         net.IP
		registered bool
		viaRecord  bool
	}
	reportedBy := map[string]int{}
	var cands []candidate
	for _, m := range machines {
		if m.Name == target.Name || !m.DeletionTimestamp.IsZero() {
			continue
		}
		seen := map[string]bool{}
		for _, a := range m.Status.Addresses {
			ip := net.ParseIP(a.Address)
			if ip == nil || !ip.IsGlobalUnicast() {
				continue
			}
			key := ip.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			reportedBy[key]++
			if !ours[key] || skip[key] {
				continue
			}
			cands = append(cands, candidate{ip: ip, registered: m.Status.NodeRef.IsDefined()})
		}
		if !targetKnown {
			continue
		}
		ip := recordedMemberAddress(m)
		if ip == nil {
			continue
		}
		key := ip.String()
		// Discarded, not contested, when the provider published it elsewhere;
		// inert when another record claims it; subtracted only by a leaving
		// Machine's own record.
		if published[key] || recordedBy[key] != 1 || recordLeaving[key] || skip[key] || seen[key] {
			continue
		}
		seen[key] = true
		cands = append(cands, candidate{ip: ip, registered: m.Status.NodeRef.IsDefined(), viaRecord: true})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		// Provenance outranks everything: a record is only consulted once every
		// provider-published member has been tried.
		if cands[i].viaRecord != cands[j].viaRecord {
			return !cands[i].viaRecord
		}
		if cands[i].registered != cands[j].registered {
			return cands[i].registered
		}
		return bytes.Compare(cands[i].ip.To16(), cands[j].ip.To16()) < 0
	})
	out := make([]leaveCandidate, 0, len(cands))
	for _, c := range cands {
		key := c.ip.String()
		// An address two Machines publish does not name one member. The record
		// pool applied the same rule above.
		if !c.viaRecord && reportedBy[key] != 1 {
			continue
		}
		out = append(out, leaveCandidate{ip: key, viaRecord: c.viaRecord})
		if len(out) == maxLeaveCandidates {
			break
		}
	}
	return out
}

// leaveExcludedHosts are the hosts the etcd-leave traffic never goes to
// directly: the control-plane endpoint and the kube-vip address.
func leaveExcludedHosts(kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster) []string {
	hosts := []string{cluster.Spec.ControlPlaneEndpoint.Host}
	if kcp.Spec.HA != nil && kcp.Spec.HA.VIP != nil {
		hosts = append(hosts, kcp.Spec.HA.VIP.Address)
	}
	return hosts
}

// leaveConn is the workload-cluster connection one etcd-leave reconcile uses.
type leaveConn struct {
	client client.Client
	// via names the apiserver that answered, for logs: a member IP, or
	// leaveViaEndpoint.
	via string
	// cm is the leave ConfigMap as read through client. It is empty, never
	// nil, when the ConfigMap does not exist.
	cm *corev1.ConfigMap
}

// connectForLeave finds an apiserver for the etcd-leave traffic of target and
// reads the leave ConfigMap through it. It tries the leaveCandidateIPs in
// order and keeps the first member whose read succeeds; a read that finds no
// ConfigMap counts as an answer. When there is no candidate, or none
// answers, it tries the endpoint client. It returns an error only when
// nothing answered, and that error names every apiserver it tried.
//
// Every answer must come from the pinned workload cluster (ADR 0015 PR-2):
// an apiserver whose identity read fails counts as not answering, and one
// that serves another cluster freezes the control plane, and connectForLeave
// returns its errWorkloadIdentityChanged error at once. In the 2026-10-17
// split, the KCP read "no EtcdMember" from the new cluster and released the
// old members' hooks; a verified connection is what makes such an absence
// mean something.
//
// With no pin there is nothing to verify against, so no apiserver is tried
// and the error wraps errWorkloadIdentityNotPinned (ADR 0015 PR-3): the
// caller treats it as nothing answering, which is bounded.
func (r *KairosControlPlaneReconciler) connectForLeave(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, target *clusterv1.Machine) (leaveConn, error) {
	return r.connectVerified(ctx, log, kcp, cluster, machines, target, true)
}

// connectForOrphans is connectForLeave for the orphan etcd-member cleanup:
// the same members in the same order, the same identity verification, but
// no read of the etcd-leave ConfigMap. The cleanup has no use for it, and a
// read of that ConfigMap is etcd-leave traffic: it must not reach a member
// that is about to leave while CAPI is still draining it (ADR 0014).
func (r *KairosControlPlaneReconciler) connectForOrphans(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine) (leaveConn, error) {
	return r.connectVerified(ctx, log, kcp, cluster, machines, &clusterv1.Machine{}, false)
}

// connectVerified is connectForLeave, reading the leave ConfigMap through the
// connection it returns only when readLeaveCM is set.
func (r *KairosControlPlaneReconciler) connectVerified(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, cluster *clusterv1.Cluster, machines []*clusterv1.Machine, target *clusterv1.Machine, readLeaveCM bool) (leaveConn, error) {
	if err := errIfIdentityFrozen(kcp, "use the workload cluster"); err != nil {
		return leaveConn{}, err
	}
	if kcp.Annotations[WorkloadClusterUIDAnnotation] == "" {
		return leaveConn{}, fmt.Errorf("no apiserver tried: %w", errWorkloadIdentityNotPinned)
	}
	factory := r.MemberClientFactory
	if factory == nil {
		factory = r.defaultMemberClient
	}
	var errs []error
	for _, cand := range leaveCandidateIPs(machines, target, leaveExcludedHosts(kcp, cluster)...) {
		ip := cand.ip
		conn, err := r.verifiedLeaveConn(ctx, log, kcp, ip, cand.viaRecord, readLeaveCM, func() (client.Client, error) { return factory(ctx, cluster, ip) })
		if err == nil {
			return conn, nil
		}
		// Only a management-provenance path can report a cluster swap, so only
		// its mismatch stops the leave. A record-sourced candidate never gets
		// here with this error: verifiedLeaveConn gave it a non-freezing
		// comparison, which reports a plain error instead.
		if errors.Is(err, errWorkloadIdentityChanged) {
			return leaveConn{}, err
		}
		log.V(1).Info("etcd-leave: member did not answer; trying the next", "machine", target.Name, "member", ip, "reason", err.Error())
		errs = append(errs, fmt.Errorf("member %s: %w", ip, err))
	}
	conn, err := r.verifiedLeaveConn(ctx, log, kcp, leaveViaEndpoint, false, readLeaveCM, func() (client.Client, error) { return r.workloadClientFor(ctx, cluster) })
	if err == nil {
		return conn, nil
	}
	if errors.Is(err, errWorkloadIdentityChanged) {
		return leaveConn{}, err
	}
	errs = append(errs, fmt.Errorf("%s: %w", leaveViaEndpoint, err))
	return leaveConn{}, errors.Join(errs...)
}

// verifiedLeaveConn is readLeaveThrough followed by the identity check on the
// same client. Without readLeaveCM it builds the client and checks its
// identity only; the connection's cm is then empty.
func (r *KairosControlPlaneReconciler) verifiedLeaveConn(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, via string, viaRecord, readLeaveCM bool, build func() (client.Client, error)) (leaveConn, error) {
	verify := r.verifyPinnedWorkloadIdentity
	if viaRecord {
		// The freezing comparison is never run on an address a node offered.
		// Tripping the freeze is not undoable here: verifyPinnedWorkloadIdentity
		// patches the marker in and emits its event before returning, so the
		// only safe design is not to call it (ADR 0014 as amended).
		verify = r.checkRecordedMemberIdentity
	}
	if !readLeaveCM {
		wc, err := build()
		if err != nil {
			return leaveConn{}, fmt.Errorf("build client: %w", err)
		}
		if err := verify(ctx, log, kcp, wc, via); err != nil {
			return leaveConn{}, err
		}
		return leaveConn{client: wc, via: via, cm: &corev1.ConfigMap{}}, nil
	}
	conn, err := readLeaveThrough(ctx, via, build)
	if err != nil {
		return leaveConn{}, err
	}
	if err := verify(ctx, log, kcp, conn.client, via); err != nil {
		return leaveConn{}, err
	}
	return conn, nil
}

// checkRecordedMemberIdentity is verifyPinnedWorkloadIdentity without the
// freeze: it requires the apiserver reached through wc to report the pinned
// identity, and on a mismatch returns an ordinary error so the caller moves to
// the next candidate.
//
// Same signature as verifyPinnedWorkloadIdentity so the two are
// interchangeable at the one call site that chooses between them.
func (r *KairosControlPlaneReconciler) checkRecordedMemberIdentity(ctx context.Context, log logr.Logger, kcp *controlplanev1beta2.KairosControlPlane, wc client.Client, via string) error {
	if err := errIfIdentityFrozen(kcp, "use workload apiserver "+via); err != nil {
		return err
	}
	pin := kcp.Annotations[WorkloadClusterUIDAnnotation]
	if pin == "" {
		return fmt.Errorf("verify the recorded member %s: %w", via, errWorkloadIdentityNotPinned)
	}
	uid, err := readWorkloadIdentity(ctx, wc, memberRequestTimeout)
	if err != nil {
		return fmt.Errorf("verify the recorded member %s: %w", via, err)
	}
	if uid != pin {
		r.recordedMemberMismatch(kcp, log, via, uid, pin)
		return fmt.Errorf("the recorded member %s reports workload cluster %s, not the pinned %s",
			via, displayUID(uid), displayUID(pin))
	}
	return nil
}

// readLeaveThrough builds a client with build and reads the leave ConfigMap
// through it.
func readLeaveThrough(ctx context.Context, via string, build func() (client.Client, error)) (leaveConn, error) {
	wc, err := build()
	if err != nil {
		return leaveConn{}, fmt.Errorf("build client: %w", err)
	}
	cm := &corev1.ConfigMap{}
	if err := wc.Get(ctx, leaveConfigMapKey, cm); err != nil {
		if !apierrors.IsNotFound(err) {
			return leaveConn{}, fmt.Errorf("read ConfigMap %s: %w", leaveConfigMapKey, err)
		}
		cm = &corev1.ConfigMap{}
	}
	return leaveConn{client: wc, via: via, cm: cm}, nil
}
