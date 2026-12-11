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

package envtest

// KD-98: a k0s HA control plane on an infrastructure provider that publishes
// no Machine addresses.
//
// Machine.status.addresses mirrors the InfraMachine's own status.addresses,
// which the v1beta2 contract makes optional and core Cluster API does not
// consume. A conformant provider may publish nothing, and the providers whose
// nodes self-discover their providerID do. The join-token path then had no
// address to match the apiserver's own default/kubernetes EndpointSlice
// against, so no token was ever minted and the control plane stayed at one
// member while the cluster reported Available.
//
// These tests drive the real reconciler against a real apiserver, with the
// init Machine's status.addresses left empty exactly as such a provider leaves
// it.

import (
	"context"
	"net"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootstrapv1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/bootstrap/v1beta2"
	controlplanev1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/controlplane/v1beta2"
	"github.com/kairos-io/cluster-api-provider-kairos/internal/controllers/controlplane"
)

// k0sNodeAddrProviderID is the providerID the init Machine and its Node agree
// on. The fallback refuses a Node whose providerID does not match the
// Machine's, so the pair has to be set up as a real provider sets it up.
const k0sNodeAddrProviderID = "beskar7://00000000-0000-0000-0000-000000000001"

// withEnvtestMembersAsWorkloadCluster is withEnvtestAsWorkloadCluster plus the
// member client the verify-before-use step needs: a node-sourced address is
// only used once the member at it proves it serves the pinned cluster, and in
// envtest every member address is the one apiserver.
func withEnvtestMembersAsWorkloadCluster(t *testing.T) func(*controlplane.KairosControlPlaneReconciler, *rest.Config) {
	return func(r *controlplane.KairosControlPlaneReconciler, cfg *rest.Config) {
		r.WorkloadClientFactory = func(context.Context, *clusterv1.Cluster) (client.Client, error) {
			return envtestWorkloadClient(t, cfg), nil
		}
		r.MemberClientFactory = func(context.Context, *clusterv1.Cluster, string) (client.Client, error) {
			return envtestWorkloadClient(t, cfg), nil
		}
	}
}

// registerInitNode gives the init Machine the providerID a real provider sets
// and creates the matching Node in the workload cluster, carrying addr as its
// InternalIP. That Node is the only place the member's address exists.
func registerInitNode(t *testing.T, ctx context.Context, c, wc client.Client, nsName, kcpName, addr string) {
	t.Helper()
	g := NewWithT(t)

	key := types.NamespacedName{Name: kcpName + "-0", Namespace: nsName}
	g.Eventually(func() error {
		m := &clusterv1.Machine{}
		if err := c.Get(ctx, key, m); err != nil {
			return err
		}
		m.Spec.ProviderID = k0sNodeAddrProviderID
		return c.Update(ctx, m)
	}, 15*time.Second, 200*time.Millisecond).Should(Succeed())

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "init-node"},
		Spec:       corev1.NodeSpec{ProviderID: k0sNodeAddrProviderID},
	}
	if err := wc.Create(ctx, node); err != nil {
		g.Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
		g.Expect(wc.Get(ctx, types.NamespacedName{Name: "init-node"}, node)).To(Succeed())
	}
	node.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeHostName, Address: "init-node"},
		{Type: corev1.NodeInternalIP, Address: addr},
	}
	g.Expect(wc.Status().Update(ctx, node)).To(Succeed())
}

// The reported bug. With no Machine address anywhere, the KCP must still find
// the init member through its Node and mint a join token pointing at it.
func TestHA_K0sJoinToken_MintsWhenTheProviderPublishesNoMachineAddress(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, cfg, _, teardown := startKCPEnvtest(t, withEnvtestMembersAsWorkloadCluster(t))
	defer teardown()
	wc := envtestWorkloadClient(t, cfg)

	const (
		nsName      = "ha-k0s-nodeaddr"
		clusterName = "ha-k0s-nodeaddr-cluster"
		kcpName     = "ha-k0s-nodeaddr-kcp"
	)
	configs := recordKairosConfigs(t, ctx, cfg, nsName)
	haFixture(t, ctx, c, nsName, clusterName, kcpName, "k0s")
	apiAddr := envtestAPIServerAddress(t, ctx, wc)

	// No addrs: this is the whole bug. The infrastructure provider published
	// nothing, so status.addresses stays empty.
	makeK0sInitJoinable(t, ctx, c, nsName, clusterName, kcpName, k0sWorkloadKubeconfig(t, cfg))
	registerInitNode(t, ctx, c, wc, nsName, kcpName, apiAddr)

	var joinCfg *bootstrapv1beta2.KairosConfig
	g.Eventually(func() string {
		joins := configs.withRole(bootstrapv1beta2.ControlPlaneRoleJoin)
		if len(joins) == 0 {
			return ""
		}
		joinCfg = joins[0]
		return joinCfg.Annotations[bootstrapv1beta2.K0sControllerJoinTokenIDAnnotation]
	}, 60*time.Second, 500*time.Millisecond).Should(MatchRegexp(`^[a-z0-9]{6}$`),
		"a joiner must be created and stamped with a token even though no Machine reports an address")

	id := joinCfg.Annotations[bootstrapv1beta2.K0sControllerJoinTokenIDAnnotation]
	secret := &corev1.Secret{}
	g.Eventually(func() string {
		_ = c.Get(ctx, types.NamespacedName{Name: bootstrapv1beta2.ControlPlaneJoinTokenSecretName(clusterName), Namespace: nsName}, secret)
		return secret.Annotations[bootstrapv1beta2.K0sControllerJoinTokenIDAnnotation]
	}, 15*time.Second, 200*time.Millisecond).Should(Equal(id))

	tok := decodeJoinTokenForTest(t, secret.Data[bootstrapv1beta2.ControlPlaneJoinTokenSecretDataKey])
	g.Expect(tok.server).To(Equal("https://"+net.JoinHostPort(apiAddr, "9443")),
		"the join API of the member found through its Node")
	g.Expect(tok.ca).To(Equal(cfg.CAData))

	// The Machine still publishes nothing: the address came from the Node and
	// the controller did not write one back.
	m := &clusterv1.Machine{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: kcpName + "-0", Namespace: nsName}, m)).To(Succeed())
	g.Expect(m.Status.Addresses).To(BeEmpty())
}

// A Node whose providerID is not the Machine's is not that Machine's member,
// so its address must not be used and nothing may be minted.
func TestHA_K0sJoinToken_RefusesANodeWhoseProviderIDDoesNotMatch(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	g := NewWithT(t)
	ctx, c, cfg, _, teardown := startKCPEnvtest(t, withEnvtestMembersAsWorkloadCluster(t))
	defer teardown()
	wc := envtestWorkloadClient(t, cfg)

	const (
		nsName      = "ha-k0s-nodeaddr-mismatch"
		clusterName = "ha-k0s-nodeaddr-mismatch-cluster"
		kcpName     = "ha-k0s-nodeaddr-mismatch-kcp"
	)
	haFixture(t, ctx, c, nsName, clusterName, kcpName, "k0s")
	apiAddr := envtestAPIServerAddress(t, ctx, wc)
	makeK0sInitJoinable(t, ctx, c, nsName, clusterName, kcpName, k0sWorkloadKubeconfig(t, cfg))
	registerInitNode(t, ctx, c, wc, nsName, kcpName, apiAddr)

	// Someone else's providerID on the Machine: the Node no longer backs it.
	key := types.NamespacedName{Name: kcpName + "-0", Namespace: nsName}
	g.Eventually(func() error {
		m := &clusterv1.Machine{}
		if err := c.Get(ctx, key, m); err != nil {
			return err
		}
		m.Spec.ProviderID = "beskar7://someone-else"
		return c.Update(ctx, m)
	}, 15*time.Second, 200*time.Millisecond).Should(Succeed())

	// Nothing is ever minted, and the control plane says why.
	g.Consistently(func() string {
		s := &corev1.Secret{}
		_ = c.Get(ctx, types.NamespacedName{Name: bootstrapv1beta2.ControlPlaneJoinTokenSecretName(clusterName), Namespace: nsName}, s)
		return s.Annotations[bootstrapv1beta2.K0sControllerJoinTokenIDAnnotation]
	}, 10*time.Second, 500*time.Millisecond).Should(BeEmpty(),
		"a Node that is not this Machine's must not supply the address a join token names")

	kcp := &controlplanev1beta2.KairosControlPlane{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: kcpName, Namespace: nsName}, kcp)).To(Succeed())
	g.Expect(kcp.Status.Replicas).To(BeNumerically("<=", 1))
}
