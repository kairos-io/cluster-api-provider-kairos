/*
Copyright 2026 The Kairos CAPI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR ANY KIND, either express or implied.
See the License for the specific language governing permissions and limitations
under the License.
*/

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kairos-io/cluster-api-provider-kairos/internal/kubevirtenv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	kairosProviderNamespace     = "kairos-capi-system"
	kairosControllerDeployName  = "kairos-capi-controller-manager"
	kairosManagerRolloutTimeout = "8m"
)

// ginkgoKubevirtLogger routes kubevirtenv output to Ginkgo (By for steps, GinkgoWriter for detail).
type ginkgoKubevirtLogger struct{}

func (ginkgoKubevirtLogger) Step(msg string) { By(msg) }

func (ginkgoKubevirtLogger) Infof(format string, args ...any) {
	_, _ = fmt.Fprintf(GinkgoWriter, format+"\n", args...)
}

func (ginkgoKubevirtLogger) Warnf(format string, args ...any) {
	_, _ = fmt.Fprintf(GinkgoWriter, "[warn] "+format+"\n", args...)
}

func (ginkgoKubevirtLogger) WriteString(s string) {
	_, _ = fmt.Fprint(GinkgoWriter, s)
}

// mgmtCluster is set in BeforeAll for specs in this Ordered block.
var mgmtCluster *PreparedKindCluster

var _ = Describe("Cluster API Provider Kairos", Ordered, ContinueOnFailure, func() {
	var (
		repoRoot    string
		workDir     string
		clusterName string
		kubeconfig  string
		dockerExe   string
		stackEnv    *kubevirtenv.Environment
	)

	BeforeAll(func(ctx context.Context) {
		By("provisioning management kind cluster (shared kubevirtenv.RunDevManagementStack — CLIs cached under <RepoRoot>/.e2e-bin)")
		var err error

		By("resolving repository root (directory containing go.mod)")
		repoRoot, err = RepoRoot()
		Expect(err).NotTo(HaveOccurred())

		// E2E_WORK_DIR overrides the default temp directory. This is important because
		// /tmp is often tmpfs (RAM-backed) and the Kairos cloud image build downloads
		// a ~32GB raw disk image which won't fit.
		if d := os.Getenv("E2E_WORK_DIR"); d != "" {
			workDir = filepath.Join(d, fmt.Sprintf("e2e-%d", GinkgoRandomSeed()))
			Expect(os.MkdirAll(workDir, 0o755)).To(Succeed())
			DeferCleanup(func() { _ = os.RemoveAll(workDir) })
		} else {
			workDir = GinkgoT().TempDir()
		}
		clusterName = fmt.Sprintf("kcapk-%d", GinkgoRandomSeed())
		kubeconfig = filepath.Join(workDir, "kubeconfig")
		dockerExe = DockerExeFromEnvOrInput("")

		kindWait := os.Getenv("E2E_KIND_CREATE_WAIT")
		if kindWait == "" {
			kindWait = "15m"
		}

		stackEnv = &kubevirtenv.Environment{
			ClusterName:    clusterName,
			WorkDir:        workDir,
			RepoRoot:       repoRoot,
			DockerExe:      dockerExe,
			Logger:         ginkgoKubevirtLogger{},
			KindCreateWait: kindWait,
			Stdout:         GinkgoWriter,
			Stderr:         GinkgoWriter,
		}

		Expect(os.MkdirAll(workDir, 0o755)).To(Succeed())
		Expect(kubevirtenv.RunDevManagementStack(ctx, stackEnv)).To(Succeed())

		_, err = os.Stat(kubeconfig)
		Expect(err).NotTo(HaveOccurred())
		mgmtCluster = &PreparedKindCluster{
			ClusterName: clusterName,
			Kubeconfig:  kubeconfig,
			ImageRef:    kubevirtenv.DevControllerImageRef,
		}

		By("kubectl sanity check against management API")
		Expect(stackEnv.KubectlAPIHealth(ctx, stackEnv.KubeconfigPath())).To(Succeed())

		// Every spec needs the provider's controllers and webhooks serving, and
		// with ContinueOnFailure or a --focus no spec can count on another having
		// waited for them first.
		By(fmt.Sprintf("kubectl rollout status deployment/%s -n %s", kairosControllerDeployName, kairosProviderNamespace))
		Expect(stackEnv.KubectlRolloutDeployment(ctx, mgmtCluster.Kubeconfig, kairosProviderNamespace, kairosControllerDeployName, kairosManagerRolloutTimeout)).To(Succeed())
	}, NodeTimeout(120*time.Minute))

	AfterAll(func(ctx context.Context) {
		if stackEnv == nil || clusterName == "" {
			return
		}
		By(fmt.Sprintf("deleting kind cluster %q", clusterName))
		teardown := &kubevirtenv.Environment{
			ClusterName: clusterName,
			WorkDir:     workDir,
			Logger:      ginkgoKubevirtLogger{},
			KindPath:    stackEnv.KindPath,
			Stdout:      GinkgoWriter,
			Stderr:      GinkgoWriter,
		}
		_ = teardown.DeleteKindCluster(ctx)
	})

	It("deploys the Kairos provider on the management cluster and creates a single-node workload cluster on KubeVirt", func(ctx context.Context) {
		Expect(mgmtCluster).NotTo(BeNil())

		const (
			wlClusterName = "e2e-workload"
			wlNamespace   = "default"
			// wlTimeout covers Cluster→Provisioned phase (much earlier than KCP
			// becoming Ready). Keep generous.
			wlTimeout = 45 * time.Minute
		)

		By("installing Kairos operator (OSArtifact builds)")
		Expect(stackEnv.InstallKairosOperator(ctx)).To(Succeed())

		By("building Kairos cloud image via OSArtifact")
		Expect(stackEnv.BuildKairosCloudImage(ctx)).To(Succeed())

		By("uploading Kairos image to CDI as DataVolume")
		Expect(stackEnv.UploadKairosDataVolume(ctx)).To(Succeed())

		cfg, err := stackEnv.RESTConfig()
		Expect(err).NotTo(HaveOccurred())
		dc, err := stackEnv.DynamicClient()
		Expect(err).NotTo(HaveOccurred())

		By("applying workload cluster manifests (single-node k3s on KubeVirt)")
		applyWorkloadClusterManifests(stackEnv, dc, cfg, wlClusterName, wlNamespace)

		By("waiting for CAPI Cluster to become Provisioned")
		waitForClusterProvisioned(ctx, dc, wlNamespace, wlClusterName, wlTimeout)

		By("waiting for KairosControlPlane to be initialized with ready replicas")
		waitForControlPlaneReady(ctx, stackEnv, dc, wlNamespace, wlClusterName, wlClusterName+"-cp", cpTimeout)

		By("verifying CAPI Machines are in Running phase")
		expectMachinesRunning(ctx, dc, wlNamespace, wlClusterName)

		By("connecting to the workload cluster and waiting for a Ready Node")
		// 15 min is generous after KCP-Ready; k3s already reports the node Ready
		// at that point. Mostly here to cover kubeconfig fetch + first Node poll.
		waitForWorkloadNodeReady(ctx, stackEnv, wlNamespace, wlClusterName, 15*time.Minute)
	})

	// kairos-io/kairos#6293: a ClusterClass can drive a KairosControlPlane. The
	// real Cluster API topology controller generates the control plane from a
	// KairosControlPlaneTemplate and writes the machine infrastructure reference
	// at the v1beta2 contract's location, and the KairosControlPlane controller
	// resolves it into an infrastructure Machine. No node boots: see
	// clusterClassManifests.
	It("drives a KairosControlPlane from a ClusterClass", func(ctx context.Context) {
		Expect(mgmtCluster).NotTo(BeNil())

		const (
			ccClusterName       = "e2e-clusterclass"
			ccSecondClusterName = "e2e-clusterclass-2"
			ccNamespace         = "default"
		)

		cfg, err := stackEnv.RESTConfig()
		Expect(err).NotTo(HaveOccurred())
		dc, err := stackEnv.DynamicClient()
		Expect(err).NotTo(HaveOccurred())

		By("applying a ClusterClass with a KairosControlPlaneTemplate on KubeVirt")
		applyClusterClass(stackEnv, dc, cfg, ccNamespace)

		By("creating a Cluster from the ClusterClass")
		applyTopologyCluster(ctx, stackEnv, dc, cfg, ccNamespace, ccClusterName)

		By("waiting for the topology controller to report TopologyReconciled=True")
		cpName := expectTopologyReconciled(ctx, dc, ccNamespace, ccClusterName, 5*time.Minute)

		By("checking the generated KairosControlPlane uses spec.machineTemplate.spec.infrastructureRef")
		expectGeneratedControlPlaneUsesTheV1beta2Reference(ctx, dc, ccNamespace, cpName)

		By("waiting for the KairosControlPlane to create a control-plane Machine on a KubevirtMachine")
		expectControlPlaneMachineCloned(ctx, dc, ccNamespace, ccClusterName, 5*time.Minute)

		// kairos-io/kairos#6336: the KairosConfigTemplate named inside the
		// KairosControlPlaneTemplate is shared by every Cluster of the class.
		// It must be owned by the ClusterClass, so deleting the first Cluster
		// does not delete it and a second Cluster of the class still gets a
		// control-plane Machine.
		By("checking the class's KairosConfigTemplate is owned by the ClusterClass")
		expectSharedConfigTemplateOwnedByClass(ctx, dc, ccNamespace, 2*time.Minute)

		By("deleting the first Cluster of the class")
		deleteTopologyCluster(ctx, dc, ccNamespace, ccClusterName, 10*time.Minute)

		By("checking the class's KairosConfigTemplate survived")
		expectSharedConfigTemplateSurvives(ctx, dc, ccNamespace)

		By("creating a second Cluster from the same ClusterClass")
		// Not deleted afterwards: the Halted VM costs nothing, and AfterAll
		// deletes the whole management cluster, before a DeferCleanup here
		// would even run.
		applyTopologyCluster(ctx, stackEnv, dc, cfg, ccNamespace, ccSecondClusterName)
		expectTopologyReconciled(ctx, dc, ccNamespace, ccSecondClusterName, 5*time.Minute)
		expectControlPlaneMachineCloned(ctx, dc, ccNamespace, ccSecondClusterName, 5*time.Minute)
	})
})
