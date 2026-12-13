# Moving a cluster to another management cluster

Last verified against: Cluster API v1.13.4 (v1beta2 contract), provider v0.2.3.

`clusterctl move` moves a workload cluster's Cluster API objects from one
management cluster to another. The workload cluster keeps running throughout;
only the objects that describe it move. This page covers what the objects this
provider owns need in order to arrive intact. Your infrastructure provider's
objects are its own concern, and so is any object you created yourself that is
not listed here.

It is a move, not a copy. `clusterctl move` pauses the Cluster, creates the
objects on the target, and then **deletes the namespaced objects from the
source**. Plan it as a one-way operation.

## Before you start

- Install the same providers at the same versions on the target management
  cluster, including this one. `clusterctl move` does not install anything.
- `clusterctl` refuses to move a cluster that is still provisioning. It
  requires the Cluster's `ControlPlaneInitialized` condition to be true and
  **every** Machine to have a `status.nodeRef`. A Machine still booting, or one
  whose Node never registered, blocks the whole move.
- Create the Secrets listed under [Secrets you must create
  yourself](#secrets-you-must-create-yourself) in the target namespace first.

## What moves on its own

`clusterctl` builds a graph from the Cluster and follows owner references, so
everything this provider owns moves because it is reachable from the Cluster:

- `KairosControlPlane` and `KairosControlPlaneTemplate`.
- `KairosConfig` and `KairosConfigTemplate`, and the bootstrap data Secret of
  each Machine.
- The infrastructure machine template and the `KairosConfigTemplate` that a
  `KairosControlPlane` references. **Since v0.1.4** the control plane makes the
  Cluster an owner of both, which is what puts them in the graph. **Since
  v0.3.2**, for a Cluster built from a ClusterClass, a template the topology
  controller did not copy for that Cluster (such as the `KairosConfigTemplate`
  named by the `KairosControlPlaneTemplate`) is owned by the ClusterClass
  instead. `clusterctl move` carries a ClusterClass together with the objects
  it owns.
- The per-cluster Secrets this provider creates, each owned by the Cluster or by
  the `KairosControlPlane`: `<cluster>-kubeconfig`,
  `<cluster>-kubeconfig-push`, `<cluster>-control-plane-join-token` and
  `<cluster>-etcd-status`.

These CRDs carry no `clusterctl.cluster.x-k8s.io/move` label, and do not need
one. `clusterctl` examines every CRD in the management cluster; the label only
force-moves objects of a kind that are *not* reachable from a Cluster. The one
object the provider labels is a template shared by the Clusters of a
ClusterClass in another namespace: that class cannot own it, so since v0.3.2
the template gets the `clusterctl.cluster.x-k8s.io/move` label instead.

### Clusters created before v0.1.4

A control plane created by an earlier version does not own its templates until
it reconciles once under v0.1.4 or later. Upgrade the provider and let the
control plane reconcile before moving, or the two templates stay behind and the
moved control plane references objects that do not exist on the target. The
first clone there then fails with a "failed to get infrastructure template"
error. If that happens, apply the two templates on the target by hand.

## Secrets you must create yourself

The Secrets you supply by reference are **not** moved. You choose their names,
and they carry no owner reference to the Cluster, so nothing links them into the
graph:

| Field | Object |
| --- | --- |
| `userPasswordSecretRef` | `KairosConfig`, `KairosConfigTemplate` |
| `tokenSecretRef` | `KairosConfig`, `KairosConfigTemplate` |
| `workerTokenSecretRef` | `KairosConfig`, `KairosConfigTemplate` |
| `k3sTokenSecretRef` | `KairosConfig`, `KairosConfigTemplate` |
| `sshFallback.identitySecretRef` | `KairosControlPlane` |
| `sshFallback.knownHostsSecretRef` | `KairosControlPlane` |

Create them in the target namespace, with the same names and contents, before
you run `clusterctl move`.

This is deliberate rather than an omission. Because a move deletes from the
source what it carries, labelling these for the move would delete them there —
and one such Secret is routinely referenced by several clusters in a namespace,
so moving one cluster would take another cluster's credentials with it. Leaving
them to the operator is the only behaviour that is safe for the clusters you are
not moving.

Two fields need no action. `controlPlaneJoinTokenSecretRef` is set by the
control-plane controller and points at `<cluster>-control-plane-join-token`,
which moves on its own. `caCertSecretRef` has never had an effect; setting it
returns an admission warning.

## Procedure

1. On the target, install the providers and wait for them to become ready.
2. On the target, create the namespace and the Secrets from the table above.
3. Move, naming the target kubeconfig:

   ```bash
   clusterctl move --to-kubeconfig=/path/to/target.kubeconfig --namespace <namespace>
   ```

   Add `--dry-run` first to print what would move without touching either
   cluster.
4. On the target, confirm the objects arrived and the control plane reports
   ready:

   ```bash
   kubectl get cluster,kairoscontrolplane,machine -n <namespace>
   kubectl get kairosconfig,kairosconfigtemplate -n <namespace>
   kubectl get secret -n <namespace>
   ```

5. Confirm the two templates the control plane references exist on the target,
   since this is what a pre-v0.1.4 cluster loses:

   ```bash
   kubectl get kairoscontrolplane <name> -n <namespace> \
     -o jsonpath='{.spec.machineTemplate.infrastructureRef.kind}/{.spec.machineTemplate.infrastructureRef.name}{"\n"}{.spec.kairosConfigTemplate.name}{"\n"}'
   ```

## After the move

The workload cluster is unaffected by the move itself: nodes keep running and
nothing re-bootstraps. What changes is which management cluster reconciles it,
so check that the new one is in control before relying on it — scale the control
plane or a `MachineDeployment` by one and confirm the Machine is created and
removed on the target.

Deleting a template is no longer harmless once the Cluster owns it. Kubernetes
collects an object when all of its owners are gone, so deleting the last Cluster
that owns a template deletes the template too. A template shared by several
Clusters survives until the last of them is deleted. If you delete a Cluster and
want to recreate it from the same manifests, apply the templates again as well.
For a Cluster built from a ClusterClass, the templates its class shares are
owned by the ClusterClass since v0.3.2, so deleting the Cluster leaves them in
place.
