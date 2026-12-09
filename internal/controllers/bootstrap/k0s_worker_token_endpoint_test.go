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

package bootstrap

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"io"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	bootstrapv1beta2 "github.com/kairos-io/cluster-api-provider-kairos/api/bootstrap/v1beta2"
)

const testWorkerBearer = "abcdef.0123456789abcdef"

// encodeK0sWorkerToken builds a token shaped like `k0s token create
// --role=worker`: a kubeconfig for user kubelet-bootstrap, gzipped and base64.
func encodeK0sWorkerToken(t *testing.T, server string) string {
	t.Helper()
	kubeconfig, err := clientcmd.Write(clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{"k0s": {
			Server:                   server,
			CertificateAuthorityData: []byte("test-ca"),
		}},
		Contexts:       map[string]*clientcmdapi.Context{"k0s": {Cluster: "k0s", AuthInfo: "kubelet-bootstrap"}},
		CurrentContext: "k0s",
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"kubelet-bootstrap": {Token: testWorkerBearer}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(kubeconfig); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// renderedK0sWorkerToken returns the kubeconfig inside the /etc/k0s/token file
// of a rendered k0s worker cloud-config.
func renderedK0sWorkerToken(t *testing.T, cloudConfig string) *clientcmdapi.Config {
	t.Helper()
	lines := strings.Split(cloudConfig, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "- path: /etc/k0s/token" {
			continue
		}
		for _, next := range lines[i+1:] {
			if strings.TrimSpace(next) == "content: |" || strings.HasPrefix(strings.TrimSpace(next), "permissions:") {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(next))
			if err != nil {
				t.Fatalf("token line is not base64: %v", err)
			}
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(gz)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := clientcmd.Load(data)
			if err != nil {
				t.Fatal(err)
			}
			return cfg
		}
	}
	t.Fatal("no /etc/k0s/token file in the rendered cloud-config")
	return nil
}

// controlPlaneKC is a control-plane KairosConfig of charCluster, labelled the
// way the KairosControlPlane labels the ones it creates.
func controlPlaneKC(name string, role bootstrapv1beta2.ControlPlaneRole) *bootstrapv1beta2.KairosConfig {
	return &bootstrapv1beta2.KairosConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{clusterv1.ClusterNameLabel: "test-cluster", clusterv1.MachineControlPlaneLabel: ""},
		},
		Spec: bootstrapv1beta2.KairosConfigSpec{Role: "control-plane", Distribution: "k0s", ControlPlaneRole: role},
	}
}

func TestGenerateCloudConfig_K0sWorkerTokenPointsAtControlPlaneEndpoint(t *testing.T) {
	scheme := charScheme(t)
	minted := encodeK0sWorkerToken(t, "https://10.0.0.7:6443")

	for name, mutate := range map[string]func(*bootstrapv1beta2.KairosConfigSpec){
		"workerToken": func(s *bootstrapv1beta2.KairosConfigSpec) { s.WorkerToken = minted },
		"workerTokenSecretRef": func(s *bootstrapv1beta2.KairosConfigSpec) {
			s.WorkerTokenSecretRef = &bootstrapv1beta2.WorkerTokenSecretReference{Name: "k0s-worker-token"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "k0s-worker-token", Namespace: "default"},
				Data:       map[string][]byte{"token": []byte(minted)},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret,
				controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit),
				controlPlaneKC("cp-1", bootstrapv1beta2.ControlPlaneRoleJoin)).Build()
			r := &KairosConfigReconciler{Client: c, Scheme: scheme}

			out, err := r.generateCloudConfig(context.Background(), log.Log, workerKC("k0s", mutate), charMachine("VSphereMachine", ""), charCluster(true))
			g.Expect(err).NotTo(HaveOccurred())

			cfg := renderedK0sWorkerToken(t, out)
			g.Expect(cfg.Clusters["k0s"].Server).To(Equal("https://10.0.0.42:6443"))
			g.Expect(cfg.Clusters["k0s"].CertificateAuthorityData).To(Equal([]byte("test-ca")))
			g.Expect(cfg.AuthInfos["kubelet-bootstrap"].Token).To(Equal(testWorkerBearer))
		})
	}
}

func TestGenerateCloudConfig_K0sWorkerTokenUnchangedWithoutEndpoint(t *testing.T) {
	g := NewWithT(t)
	scheme := charScheme(t)
	minted := encodeK0sWorkerToken(t, "https://10.0.0.7:6443")
	r := &KairosConfigReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}

	kc := workerKC("k0s", func(s *bootstrapv1beta2.KairosConfigSpec) { s.WorkerToken = minted })
	out, err := r.generateCloudConfig(context.Background(), log.Log, kc, charMachine("VSphereMachine", ""), charCluster(false))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(out).To(ContainSubstring(minted))
}

func TestGenerateCloudConfig_K0sWorkerTokenUnchangedOnSingleControlPlane(t *testing.T) {
	g := NewWithT(t)
	scheme := charScheme(t)
	minted := encodeK0sWorkerToken(t, "https://10.0.0.7:6443")
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleSingle)).Build()
	r := &KairosConfigReconciler{Client: c, Scheme: scheme}

	kc := workerKC("k0s", func(s *bootstrapv1beta2.KairosConfigSpec) { s.WorkerToken = minted })
	out, err := r.generateCloudConfig(context.Background(), log.Log, kc, charMachine("VSphereMachine", ""), charCluster(true))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(out).To(ContainSubstring(minted))
}

func TestK0sEndpointInAPISANs(t *testing.T) {
	scheme := charScheme(t)
	otherCluster := controlPlaneKC("other-cp-0", bootstrapv1beta2.ControlPlaneRoleInit)
	otherCluster.Labels[clusterv1.ClusterNameLabel] = "other-cluster"

	tests := []struct {
		name    string
		objects []client.Object
		machine *clusterv1.Machine
		cluster *clusterv1.Cluster
		want    bool
	}{
		{name: "HA init member", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit)}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: true},
		{name: "HA join member", objects: []client.Object{controlPlaneKC("cp-1", bootstrapv1beta2.ControlPlaneRoleJoin)}, machine: charMachine("Metal3Machine", ""), cluster: charCluster(true), want: true},
		{name: "single control plane", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleSingle)}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: false},
		{name: "HA member of another cluster", objects: []client.Object{otherCluster}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: false},
		{name: "no control-plane KairosConfig", machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: false},
		{name: "KubeVirt LoadBalancer endpoint", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleSingle)}, machine: charMachine("KubevirtMachine", ""), cluster: charCluster(true), want: true},
		{name: "endpoint not set", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit)}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(false), want: false},
		{name: "no cluster", machine: charMachine("KubevirtMachine", ""), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()
			got, err := k0sEndpointInAPISANs(context.Background(), c, JoinRequest{Machine: tt.machine, Cluster: tt.cluster})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestK0sWorkerTokenForEndpoint(t *testing.T) {
	minted := encodeK0sWorkerToken(t, "https://10.0.0.7:6443")
	withEndpoint := func(host string, port int32) *clusterv1.Cluster {
		return &clusterv1.Cluster{Spec: clusterv1.ClusterSpec{ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: host, Port: port}}}
	}

	tests := []struct {
		name    string
		token   string
		cluster *clusterv1.Cluster
		server  string
	}{
		{name: "VIP endpoint", token: minted, cluster: withEndpoint("192.168.1.100", 6443), server: "https://192.168.1.100:6443"},
		{name: "IPv6 endpoint", token: minted, cluster: withEndpoint("fd00::100", 6443), server: "https://[fd00::100]:6443"},
		{name: "endpoint not set", token: minted, cluster: withEndpoint("", 0), server: "https://10.0.0.7:6443"},
		{name: "endpoint without port", token: minted, cluster: withEndpoint("192.168.1.100", 0), server: "https://10.0.0.7:6443"},
		{name: "no cluster", token: minted, cluster: nil, server: "https://10.0.0.7:6443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			out := k0sWorkerTokenForEndpoint(tt.token, tt.cluster)
			raw, err := base64.StdEncoding.DecodeString(out)
			g.Expect(err).NotTo(HaveOccurred())
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			g.Expect(err).NotTo(HaveOccurred())
			data, err := io.ReadAll(gz)
			g.Expect(err).NotTo(HaveOccurred())
			cfg, err := clientcmd.Load(data)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cfg.Clusters["k0s"].Server).To(Equal(tt.server))
		})
	}

	t.Run("a token it cannot read is kept", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(k0sWorkerTokenForEndpoint("not-a-k0s-token", withEndpoint("192.168.1.100", 6443))).To(Equal("not-a-k0s-token"))
	})
}
