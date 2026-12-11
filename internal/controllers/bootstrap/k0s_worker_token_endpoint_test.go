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

// On KubeVirt the token names the LoadBalancer Service address, which is the
// one in api.sans, even when Cluster.spec.controlPlaneEndpoint names another.
func TestGenerateCloudConfig_K0sWorkerTokenOnKubevirtUsesTheLoadBalancerService(t *testing.T) {
	g := NewWithT(t)
	scheme := charScheme(t)
	minted := encodeK0sWorkerToken(t, "https://10.0.0.7:6443")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lbService("192.168.50.10", "", 6443)).Build()
	r := &KairosConfigReconciler{Client: c, Scheme: scheme}

	kc := workerKC("k0s", func(s *bootstrapv1beta2.KairosConfigSpec) { s.WorkerToken = minted })
	out, err := r.generateCloudConfig(context.Background(), log.Log, kc, charMachine("KubevirtMachine", ""), charCluster(true))
	g.Expect(err).NotTo(HaveOccurred())

	cfg := renderedK0sWorkerToken(t, out)
	g.Expect(cfg.Clusters["k0s"].Server).To(Equal("https://192.168.50.10:6443"))
	g.Expect(cfg.AuthInfos["kubelet-bootstrap"].Token).To(Equal(testWorkerBearer))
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

// lbService is the <cluster>-control-plane-lb Service of charCluster, with the
// given ingress and port. An empty ip and hostname leave it without ingress.
func lbService(ip, hostname string, port int32) *corev1.Service {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-control-plane-lb", Namespace: "default"},
	}
	if port != 0 {
		svc.Spec.Ports = []corev1.ServicePort{{Name: "api", Port: port}}
	}
	if ip != "" || hostname != "" {
		svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip, Hostname: hostname}}
	}
	return svc
}

// endpointCluster is charCluster with the given control-plane endpoint.
func endpointCluster(host string, port int32) *clusterv1.Cluster {
	c := charCluster(false)
	c.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: host, Port: port}
	return c
}

func TestK0sWorkerTokenServer(t *testing.T) {
	scheme := charScheme(t)
	otherCluster := controlPlaneKC("other-cp-0", bootstrapv1beta2.ControlPlaneRoleInit)
	otherCluster.Labels[clusterv1.ClusterNameLabel] = "other-cluster"
	kubevirt := charMachine("KubevirtMachine", "")

	tests := []struct {
		name    string
		objects []client.Object
		machine *clusterv1.Machine
		cluster *clusterv1.Cluster
		want    string
	}{
		{name: "HA init member", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit)}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: "10.0.0.42:6443"},
		{name: "HA join member", objects: []client.Object{controlPlaneKC("cp-1", bootstrapv1beta2.ControlPlaneRoleJoin)}, machine: charMachine("Metal3Machine", ""), cluster: charCluster(true), want: "10.0.0.42:6443"},
		{name: "single control plane", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleSingle)}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: ""},
		{
			name: "single member beside join members after a scale from 1 to 3",
			objects: []client.Object{
				controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleSingle),
				controlPlaneKC("cp-1", bootstrapv1beta2.ControlPlaneRoleJoin),
				controlPlaneKC("cp-2", bootstrapv1beta2.ControlPlaneRoleJoin),
			},
			machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: "",
		},
		{name: "HA member of another cluster", objects: []client.Object{otherCluster}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: ""},
		{name: "no control-plane KairosConfig", machine: charMachine("VSphereMachine", ""), cluster: charCluster(true), want: ""},
		{name: "endpoint not set", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit)}, machine: charMachine("VSphereMachine", ""), cluster: charCluster(false), want: ""},
		{name: "no cluster", machine: kubevirt, want: ""},

		// KubeVirt: the LoadBalancer Service address is the one in api.sans,
		// whatever Cluster.spec.controlPlaneEndpoint says.
		{name: "KubeVirt Service address differs from the Cluster endpoint", objects: []client.Object{lbService("192.168.50.10", "", 6443)}, machine: kubevirt, cluster: charCluster(true), want: "192.168.50.10:6443"},
		{name: "KubeVirt Service address with no Cluster endpoint", objects: []client.Object{lbService("192.168.50.10", "", 6443)}, machine: kubevirt, cluster: charCluster(false), want: "192.168.50.10:6443"},
		{name: "KubeVirt Service on another port", objects: []client.Object{lbService("192.168.50.10", "", 7443)}, machine: kubevirt, cluster: charCluster(true), want: "192.168.50.10:7443"},
		{name: "KubeVirt Service without ports", objects: []client.Object{lbService("192.168.50.10", "", 0)}, machine: kubevirt, cluster: charCluster(true), want: "192.168.50.10:6443"},
		{name: "KubeVirt Service hostname ingress", objects: []client.Object{lbService("", "cp.example.test", 6443)}, machine: kubevirt, cluster: charCluster(true), want: "cp.example.test:6443"},
		{name: "KubeVirt Service without ingress", objects: []client.Object{lbService("", "", 6443)}, machine: kubevirt, cluster: charCluster(true), want: ""},
		{name: "KubeVirt without a Service", machine: kubevirt, cluster: charCluster(true), want: ""},
		{name: "KubeVirt Service hostname that is not a DNS name", objects: []client.Object{lbService("", "not a host", 6443)}, machine: kubevirt, cluster: charCluster(true), want: ""},
		{name: "Cluster endpoint that is not a DNS name", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit)}, machine: charMachine("VSphereMachine", ""), cluster: endpointCluster("cp.example.test/x", 6443), want: ""},
		{name: "Cluster endpoint DNS name", objects: []client.Object{controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleInit)}, machine: charMachine("VSphereMachine", ""), cluster: endpointCluster("cp.example.test", 6443), want: "cp.example.test:6443"},
		{name: "KubeVirt single control plane", objects: []client.Object{lbService("192.168.50.10", "", 6443), controlPlaneKC("cp-0", bootstrapv1beta2.ControlPlaneRoleSingle)}, machine: kubevirt, cluster: charCluster(true), want: "192.168.50.10:6443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()
			got, err := k0sWorkerTokenServer(context.Background(), c, JoinRequest{Machine: tt.machine, Cluster: tt.cluster})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestK0sWorkerTokenForServer(t *testing.T) {
	minted := encodeK0sWorkerToken(t, "https://10.0.0.7:6443")

	tests := []struct {
		name   string
		server string
		want   string
	}{
		{name: "IPv4", server: "192.168.1.100:6443", want: "https://192.168.1.100:6443"},
		{name: "IPv6", server: "[fd00::100]:6443", want: "https://[fd00::100]:6443"},
		{name: "hostname", server: "cp.example.test:7443", want: "https://cp.example.test:7443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			out := k0sWorkerTokenForServer(context.Background(), minted, tt.server)
			raw, err := base64.StdEncoding.DecodeString(out)
			g.Expect(err).NotTo(HaveOccurred())
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			g.Expect(err).NotTo(HaveOccurred())
			data, err := io.ReadAll(gz)
			g.Expect(err).NotTo(HaveOccurred())
			cfg, err := clientcmd.Load(data)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cfg.Clusters["k0s"].Server).To(Equal(tt.want))
			g.Expect(cfg.Clusters["k0s"].CertificateAuthorityData).To(Equal([]byte("test-ca")))
			g.Expect(cfg.AuthInfos["kubelet-bootstrap"].Token).To(Equal(testWorkerBearer))
		})
	}

	t.Run("a token it cannot read is kept", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(k0sWorkerTokenForServer(context.Background(), "not-a-k0s-token", "192.168.1.100:6443")).To(Equal("not-a-k0s-token"))
	})
}
