# Upgrading Kairos CAPI Provider

## v0.3.1 → v0.3.2

Full release notes: [v0.3.2](release-notes/v0.3.2.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.3.2. No CRD changes.

### ClusterClass templates are owned by the ClusterClass

For a Cluster built from a ClusterClass, a template the control plane
references but the topology controller did not copy for that Cluster is now
owned by the ClusterClass instead of the Cluster. That is the
`KairosConfigTemplate` named by the `KairosControlPlaneTemplate`, and a
machine template named there when the class sets no
`controlPlane.machineInfrastructure`. Before, the first Cluster of the class
was the template's only owner, so deleting that Cluster deleted the template
and later Clusters of the class never got a control-plane Machine.

**Required operator action: none**, when you upgrade with `clusterctl` or the
flat manifest.

- **RBAC managed by hand:** the control-plane controller needs `get` on
  `clusterclasses` in the `cluster.x-k8s.io` group. Without it, the
  `KairosControlPlane` of a Cluster built from a ClusterClass fails to
  reconcile with a `forbidden` error.
- **Existing templates:** a shared template that an earlier version gave a
  single Cluster as owner gets the ClusterClass as a second owner on the next
  reconcile, so deleting that Cluster no longer deletes it. A template that
  was already deleted is not recreated; re-apply your ClusterClass manifests.
- **ClusterClass in another namespace:** it cannot own the template, so the
  template gets the `clusterctl.cluster.x-k8s.io/move` label instead and the
  Cluster's owner reference is removed from it.
- **Deleting a ClusterClass** now deletes these templates too, as it already
  did for the templates the class names directly.

## v0.3.0 → v0.3.1

Full release notes: [v0.3.1](release-notes/v0.3.1.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.3.1. No CRD changes.

### k0s worker tokens name the control-plane endpoint

The bootstrap controller now rewrites the server in a k0s worker join token
from the control-plane member that created it to a stable address the serving
certificate covers: the `<cluster>-control-plane-lb` Service address on
KubeVirt, and `Cluster.spec.controlPlaneEndpoint` elsewhere when every
control-plane member is an HA member. In every other case the token is kept as
minted, as before.

**Required operator action: none.**

**Existing workers are not changed.** Bootstrap data is rendered once per
Machine, so only workers created after the upgrade get the new token. To move
existing k0s workers on an HA control plane off a single member, replace them,
for example with a `MachineDeployment` rollout.

## v0.2.3 → v0.3.0

Full release notes: [v0.3.0](release-notes/v0.3.0.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.3.0. `metadata.yaml` now lists the 0.3 series, with the same v1beta2
contract. The `KairosControlPlane` and `KairosControlPlaneTemplate` CRDs gain
`spec.machineTemplate.spec.infrastructureRef`; no field is removed.

### The etcd leave records a member address, and the annotation is reserved

A control-plane `Machine` whose infrastructure provider publishes no
`status.addresses` left the etcd leave with nowhere to dial but the
control-plane endpoint, which is the leaving member's own API server whenever
that member holds the VIP. `status.addresses` is optional in the Cluster API
v1beta2 contract, so this is a supported provider, not a broken one. The
control plane now records one verified address per such Machine in
`controlplane.cluster.x-k8s.io/member-address` and dials it, after every
provider-published member.

**Required operator action: none** on a cluster whose infrastructure provider
publishes addresses. A record is written only for a Machine that publishes
none, and a published address always wins outright.

**Action needed only if you set that annotation yourself.** The key is now
reserved, as the etcd-leave annotations are (KD-92): `machineTemplate.metadata`
no longer copies it, at create or onto existing Machines. The controller writes
it only from an address that proved it serves the pinned workload cluster, and
writes it once, so a value already on a Machine is never replaced.

Remove the key from `machineTemplate.metadata` before you upgrade, then check
the control-plane Machines for a value the template left behind:

```bash
kubectl get machines -n <namespace> -l cluster.x-k8s.io/control-plane \
  -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.annotations.controlplane\.cluster\.x-k8s\.io/member-address}{"\n"}{end}'
```

Remove each value you did not expect:

```bash
kubectl annotate machine -n <namespace> <machine-name> controlplane.cluster.x-k8s.io/member-address-
```

The controller writes its own verified value on the next reconcile. A value
left in place is bounded, but not harmless:

- It is never replaced, so on a Machine whose provider publishes no address it
  permanently blocks the verified record, and that Machine's leave keeps
  falling back to the endpoint and the roughly 15-minute
  `EtcdMemberLeaveTimedOut` path, which is the behaviour before this release.
- A template that put the same value on every control-plane Machine is inert
  as a leave candidate, because an address two records claim is never a
  candidate. It still blocks the verified record, as above.
- A value on only one Machine is dialled. A mismatch drops it with a
  `RecordedMemberIdentityMismatch` Warning event and does not freeze the
  control plane, so it cannot stall a rollout, but it does cost one dial per
  leave to an address the controller never chose.

Notes:

- The record never outranks the infrastructure provider. A record that
  restates a published address is discarded, and records are tried only after
  every published member.
- A recorded address is never pinned as the workload identity, and a mismatch
  on one never freezes the control plane. Only a provider-published address or
  the endpoint does that, unchanged from the previous release.
- The controller does not remove the annotation from a Machine that is not
  being deleted, unlike the etcd leave's bookkeeping annotations. It is state
  the controller writes while the Machine is healthy, not during a deletion.
- Nothing is recorded while the workload identity is frozen, or before it is
  pinned. A frozen control plane makes no outbound member connections at all.

### `machineTemplate.infrastructureRef` is deprecated

`KairosControlPlane` and `KairosControlPlaneTemplate` gained
`spec.machineTemplate.spec.infrastructureRef`, the Cluster API v1beta2
contract's location for the machine infrastructure template reference. It is a
`ContractVersionedObjectReference`: `apiGroup`, `kind` and `name`, with the API
version resolved from the referenced CRD's contract labels.

`spec.machineTemplate.infrastructureRef` still works and is still read when the
new field is unset. It is no longer required by the schema.

**Required operator action: none.** Existing objects keep working unchanged.

**Action needed only to use ClusterClass.** Cluster API's topology controller
writes the reference to `spec.machineTemplate.spec.infrastructureRef` and never
to the deprecated field, so a `KairosControlPlaneTemplate` for a ClusterClass
must use the new one:

```yaml
spec:
  template:
    spec:
      machineTemplate:
        spec:
          infrastructureRef:
            apiGroup: infrastructure.cluster.x-k8s.io
            kind: Beskar7MachineTemplate
            name: my-control-plane-template
```

Notes:

- Setting both is allowed, and is the state a control plane the topology
  generated from a template with a legacy reference lands in. The new field
  wins. The webhook warns if the two name different templates, because then
  only one of them is in effect. Nothing is ever mirrored or written back
  between the two.
- A `KairosControlPlane` must have at least one of the two. A
  `KairosControlPlaneTemplate` may have neither, because the topology
  controller supplies it.
- One edge case becomes stricter. `machineTemplate.infrastructureRef: {}` was
  schema-valid before, since every subfield of `ObjectReference` is optional,
  and it never worked. Such an object is now rejected on its next update until
  one of the two references is set properly.
- The new reference carries no namespace. The template is always in the
  `KairosControlPlane`'s own namespace, which is what the deprecated field's
  namespace defaulting and cross-namespace refusal amounted to. That rule still
  applies to the deprecated field.

The deprecated field will not be removed before Cluster API removes its own
v1beta1-contract compatibility.

### The CRDs now declare only the v1beta2 contract

The four CRDs used to carry two Cluster API contract labels,
`cluster.x-k8s.io/v1beta1: v1beta2` and `cluster.x-k8s.io/v1beta2: v1beta2`,
so that an older Cluster API core could resolve our object references. They
now carry only the v1beta2 one, which is the contract
`config/clusterctl/metadata.yaml` has declared for every release series.

**Why.** Two labels whose value is the same API version make the contract
ambiguous. Cluster API's topology (ClusterClass) controller resolves a control
plane's contract with `GetContractVersionForVersion`, which ranges over the
CRD's label map and returns on the first key whose value matches the object's
version. With both labels present the answer was whichever key Go's randomised
map iteration reached first, and the topology path resolves it several times
per reconcile, so a read could take the v1beta1 path while a write in the same
reconcile took the v1beta2 path. Every other Cluster API controller uses a
different, deterministic resolver that always answered v1beta2, which is why
nothing outside ClusterClass and `clusterctl describe --show-templates` ever
saw it.

**Required operator action: none,** for any supported management cluster. The
label this removes only matters to a Cluster API core older than v1.11, and
this provider requires v1.13.4 or later. `clusterctl upgrade`, `make deploy`
and the flat manifest all apply the new label set.

If you install CRDs by hand, keep using `kustomize build config/crd` rather
than `kubectl apply -f config/crd/bases/`: the generated bases still carry no
contract label at all, and without one Cluster API core cannot resolve this
provider's references.

## Any version: providers registered as `kairos` in `clusterctl.yaml`

The provider is registered upstream as `kairos-io`, and the install docs now
use that name. An existing install keeps the name it was installed under, and
`clusterctl upgrade` reads the provider's repository from the configuration
entry with that recorded name. Keep your `name: "kairos"` entries to upgrade it
as before. To switch to `kairos-io`, run `clusterctl delete` with the old name,
then `clusterctl init` with the new one; see
[INSTALL.md: Existing installs registered as `kairos`](INSTALL.md#existing-installs-registered-as-kairos).

## v0.2.2 → v0.2.3

Full release notes: [v0.2.3](release-notes/v0.2.3.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.2.3. The `KairosConfig` CRD gains validation rules; no field is added or
removed.

### Check `KairosConfig` role, distribution and hostname before upgrading

This release adds four validation rules to the `KairosConfig` CRD (KD-88).
They arrive with `clusterctl upgrade` or the flat manifest, which update the
CRD; a new controller image on its own does not carry them. After the
upgrade, an update is rejected with `Forbidden` on the field when it:
- changes `spec.role` or `spec.distribution` of any `KairosConfig`;
- sets, changes or clears `spec.hostname` of a control-plane `KairosConfig`
  (`role: control-plane`);
- removes `spec`.

A full-object update (`kubectl replace`, or any PUT) that omits `role` or
`distribution` gets their defaults first, `worker` and `k0s`, and is rejected
when the default differs from the stored value. Every other update works as
before. Creating a `KairosConfig` is not affected, so `MachineSet` scale-ups,
`clusterctl move` and restores from a backup keep working, and
`KairosConfigTemplate` is not restricted. No stored object becomes invalid.
To change one of these fields after the upgrade, replace the Machine.

Before upgrading:
- Revert any edit to these fields that you mean to revert, for example on a
  `KairosConfig` that a v0.2.2 `DistributionMismatch` hold names. After the
  upgrade, only replacing the Machine changes them.
- Make sure tools that write `KairosConfig` objects directly, such as GitOps
  pipelines or scripts, send the stored `role`, `distribution` and, for
  control-plane configs, `hostname` (omit it where none is stored). Otherwise
  every sync is rejected.

List the stored values:

```bash
kubectl get kairosconfigs -A \
  -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,ROLE:.spec.role,DISTRIBUTION:.spec.distribution,HOSTNAME:.spec.hostname
```

`<none>` in the `HOSTNAME` column means no hostname is stored.

### Behaviour changes to expect

- **Control-plane Machines record their node name.** Each control-plane
  Machine now carries the annotation
  `controlplane.cluster.x-k8s.io/rendered-node-name`, and the k0s etcd leave
  of a Machine without a Node uses it instead of reading the Machine's
  `KairosConfig` (KD-91). Existing control-plane Machines that are not being
  deleted get the annotation on the first reconcile after the upgrade, one
  patch per Machine; a Machine whose name cannot be determined, or is not a
  lowercase DNS-1123 label, keeps the previous lookup, and so does a Machine
  that is already being deleted when you upgrade. Do not set the key in
  `machineTemplate.metadata`: it is not copied. See
  [HIGH_AVAILABILITY.md: A k0s Machine without a Node still leaves etcd](HIGH_AVAILABILITY.md#day-2-etcd-health-and-quorum-safe-replacement).
- A downgrade ignores the annotation and returns to the previous lookup.
- **The etcd leave checks every control-plane Machine of the Cluster**
  (KD-93). Before, a leaving Machine's name and its `EtcdMember`'s peer
  address were checked only against Machines this `KairosControlPlane` owns.
  Control-plane Machines of the same Cluster with another owner, or none,
  now count too, so a leave whose member may be theirs is released with
  `EtcdMemberLeaveTimedOut` without being run. Nothing changes for a Cluster
  whose control-plane Machines all belong to one `KairosControlPlane`.
- **A leave whose checks cannot run is now released after ~15 minutes.**
  The checks above now list the control-plane Machines of the Cluster. When
  that listing fails, or a node name the checks need cannot be read from a
  `KairosConfig`, the leave is held for the usual ~15 minutes and then
  released with `EtcdMemberLeaveTimedOut`, without being handed to k0s, like
  every other etcd-leave wait. Before, an unreadable node name held the leave
  of a Machine without a Node for as long as the error lasted.
- **Two new Warning events.** `EtcdLeaveNodeNameContradictsKairosConfig`
  appears when the `KairosConfig` of a leaving Machine without a Node
  renders another node name than the recorded one; the leave proceeds with the
  recorded name. `EtcdLeaveNodeNameUnusable` appears when, after the leave of a
  Machine without a Node was requested, its name is no longer a lowercase
  DNS-1123 label, or another control-plane Machine of the Cluster may go by
  it; the leave is held until the name is restored or the usual time limit
  passes. Both are recorded on the `KairosControlPlane`.
- **A k0s member's absence from the etcd-status Secret no longer ends its
  etcd leave** (KD-94). Before, once the leave of a control-plane Machine with
  a Node was requested, it ended, and its hook was removed, as soon as the
  node had no entry in `<cluster>-etcd-status`. Nodes write that entry once,
  at boot, and nothing removes it, so a missing entry never meant the member
  had left: it was missing when, for example, the node never reported,
  reported under a name other than its Node name, or the Secret was deleted
  or recreated, and the member could still be voting.
  The leave now ends only when the node acks it, when k0s reports the member
  not joined after the leave is handed to it, or with
  `EtcdMemberLeaveTimedOut`: after ~5 minutes when k0s has no `EtcdMember`
  to hand the leave to, and at the latest after ~15 minutes. Expect the
  deletion of such a Machine to wait for one of those instead of finishing at
  once; the rollout and the orphan-member cleanup wait with it.
- **`machineTemplate.metadata` no longer copies the etcd-leave annotations**
  (KD-92). The etcd-leave pre-terminate hook
  (`pre-terminate.delete.hook.machine.cluster.x-k8s.io/kairos-etcd-leave`)
  and `controlplane.cluster.x-k8s.io/etcd-leave-requested-at`,
  `etcd-leave-unreachable-since`, `etcd-member-leave-requested-at` and
  `etcd-member-leave-member-id` are now reserved, as `rendered-node-name` is.
  Before, a template that set one of them put it on every control-plane
  Machine. A template hook made k3s and single-node Machines wait on a k0s
  etcd leave when deleted, and could be put back after the controller
  removed it. The other four made a later leave start as if it had already
  been requested. If your template sets any of them, remove the entry before
  you upgrade; the controller ignores it from then on. A control-plane Machine
  that is already being deleted when you upgrade keeps what the template gave
  it, because Machines being deleted are left as they are (see below). Check
  such Machines for these keys: a value equal to the one in your template was
  put there by the template, and you can remove it with
  `kubectl annotate machine -n <namespace> <machine-name> <key>-` so that the
  Machine's etcd leave starts from the beginning.
- **The etcd-leave annotations are removed from Machines that are not being
  deleted.** The controller writes them only during a deletion, so on the
  first reconcile after the upgrade it removes any of the four it finds on
  another Machine, and logs it. It does not remove the etcd-leave hook from
  a Machine, because the hook decides whether the Machine gets an etcd leave.
  If a template put the hook on k3s or single-node control-plane Machines
  before this release, remove it from each of them yourself:

  ```bash
  kubectl annotate machine -n <namespace> <machine-name> pre-terminate.delete.hook.machine.cluster.x-k8s.io/kairos-etcd-leave-
  ```

  On a k3s control plane, until you do, the `KairosControlPlane` holds every
  membership change with `DistributionMismatch`, and its message names those
  Machines ("KairosConfig contradicts the k0s etcd-leave hook").
  Remove the hook; you do not need to delete the Machines.
- **Machines being deleted no longer receive `machineTemplate.metadata`.**
  The metadata sync skips them, so another controller's pre-terminate or
  pre-drain hook in the template is no longer put back after that controller
  removes it.

## v0.2.1 → v0.2.2

Full release notes: [v0.2.2](release-notes/v0.2.2.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.2.2. There is no CRD schema change; only the description of
`spec.distribution` changes.

### Check the control-plane distribution before upgrading

From v0.2.2, a `KairosControlPlane` checks its `spec.distribution` against
the distribution its control-plane Machines' `KairosConfig` objects record. A
control plane is held right after the upgrade when Machines exist and:
- its `spec.distribution` differs from what they record;
- they record different distributions; or
- none of their `KairosConfig` objects can be read.

While held, `Ready` is False with reason `DistributionMismatch`, and the
control plane creates and deletes no control-plane Machines (no scale-up,
scale-down, rollout or remediation), mints or extends no join tokens, and
removes no orphaned etcd members. A k0s member that is still joining when the
hold starts does not get its join token extended, so its join can fail if the
hold outlasts the token. A consistent control plane sees no change, and an
empty `spec.distribution` gets its Machines' value written back.

List both sides before upgrading. Control planes, by cluster:

```bash
kubectl get kairoscontrolplanes -A \
  -o jsonpath='{range .items[*]}{.metadata.namespace}{"\t"}{.metadata.labels.cluster\.x-k8s\.io/cluster-name}{"\t"}{.metadata.name}{"\t"}{.spec.distribution}{"\n"}{end}'
```

Control-plane `KairosConfig` objects, by cluster:

```bash
kubectl get kairosconfigs -A -l cluster.x-k8s.io/control-plane \
  -o jsonpath='{range .items[*]}{.metadata.namespace}{"\t"}{.metadata.labels.cluster\.x-k8s\.io/cluster-name}{"\t"}{.metadata.name}{"\t"}{.spec.distribution}{"\n"}{end}'
```

For each cluster, the last column of the second list should show one value,
equal to the control plane's `spec.distribution` or with that field empty.
Where it does not:
- **`spec.distribution` differs:** set it back to what the `KairosConfig`
  objects record, or remove it, on the `KairosControlPlane` or, for a
  ClusterClass, on its `KairosControlPlaneTemplate`. The recorded value is
  what the nodes were built with unless a `KairosConfig` was edited since:
  confirm what the nodes run first.
- **The `KairosConfig` objects disagree:** confirm what each node runs, set
  `spec.distribution` to the distribution the cluster runs, then delete the
  Machines whose nodes run the other one. The controller does not delete them
  on its own.

Changing the distribution of a running control plane is not supported: create
a new Cluster.

### Behaviour changes to expect

- **New events on the `KairosControlPlane`.**
  - A hold emits a Warning event with the hold's reason that names
    `spec.distribution`, the template and the Machines per distribution, and
    leaving it emits `DistributionMismatchResolved`.
  - An empty `spec.distribution` written from the Machines emits
    `DistributionRestored`; one written from the `KairosConfigTemplate`,
    when there are no Machines, emits `DistributionInherited`.
  - A failed write emits `DistributionWriteFailed`.
  - A departing Machine whose `KairosConfig` contradicts its etcd-leave hook
    emits `EtcdLeaveHookContradictsKairosConfig` and still runs the etcd
    leave.

  A held control plane rechecks every 60 seconds, so a fixed template is
  picked up within a minute. See
  [API_REFERENCE.md: KairosControlPlane events](API_REFERENCE.md#kairoscontrolplane-events).
- **Changing `spec.distribution` between two non-empty values is admitted
  with a warning**, not rejected. When Machines exist, the controller then
  holds the control plane until the value is set back.
- **A `kubeadm` `KairosConfigTemplate` is refused even with an explicit
  `spec.distribution`.** A `KairosControlPlane` with an explicit `k0s` or
  `k3s` that references one reports `Ready` False with reason
  `UnsupportedDistribution` and creates and deletes no Machines. Before, it
  built control-plane Machines from the kubeadm worker spec. Reference a
  `k0s` or `k3s` `KairosConfigTemplate` instead.
- **`KairosControlPlaneTemplate` no longer defaults `distribution` to `k0s`.**
  A `KairosControlPlane` stamped from a template without the field leaves it
  empty and takes the `KairosConfigTemplate`'s distribution. Templates created
  by v0.2.1 or earlier keep the `distribution: k0s` they were stored with. Set
  it to the distribution your control planes run, or remove it. Removing it
  is safe from v0.2.2: Cluster API topology removes it from the existing
  control planes too, and the controller writes back what their Machines run.
- **k0s post-bootstrap no longer holds up the boot.** The post-bootstrap
  units are started with `systemctl --no-block`, so users and SSH keys from
  the same cloud-config are applied without waiting for the join. On CAPK k0s
  control planes, the load-balancer SAN update no longer starts on the live
  installer or in recovery. This reaches only Machines created after the
  upgrade: bootstrap data is not re-rendered.

## v0.2.0 → v0.2.1

### Behaviour changes to expect

- **Control-plane `spec.hostname` is validated.** A new or changed
  `spec.hostname` on a control-plane `KairosConfig` must be a lowercase
  DNS-1123 label (at most 63 characters of `a-z`, `0-9` and `-`) without
  `{{`, and a `KairosControlPlane` refuses to create Machines from a
  referenced `KairosConfigTemplate` whose hostname breaks that rule (Warning
  event `InvalidControlPlaneHostname`). Existing objects are unaffected until
  the field is changed, and worker configs are not checked.
- **New control-plane Machines get random names**, `<kcp-name>-<5
  characters>`, in place of `-0`, `-1`, `-2`. Nothing to do on the upgrade;
  see [the section below](#control-plane-machine-names-are-random-and-never-reused).

- **Pre-seed the workload identity pin on existing HA clusters.** Existing HA
  control planes are pinned on the first reconcile after the upgrade, to
  whatever cluster answers then. To be sure that is the right one, verify the
  `kube-system` UID through every control-plane member and set the pin
  annotation by hand before upgrading; a pre-set pin is never replaced. See
  [Before upgrading an existing HA cluster](HIGH_AVAILABILITY.md#before-upgrading-an-existing-ha-cluster).
- **While a control plane is frozen**, anything that waits on the Cluster
  being `Ready` or `Available` (GitOps health checks, for example) holds.
  That is intended, and worker joins continue. See the
  [runbook](HIGH_AVAILABILITY.md#runbook-workloadclusteridentitychanged).
- **The k0s join guard reaches only control-plane members created after the
  upgrade.** Bootstrap data is not re-rendered.

### Control-plane Machine names are random and never reused

New control-plane Machines are named `<kcp-name>-<5 random characters>`, as
the upstream kubeadm control plane names them, in place of `<kcp-name>-0`,
`-1`, `-2`. Their `KairosConfig` and infrastructure Machine have the same name,
and so, by default, do the node's hostname, its Node, and its etcd member. The
old names gave the next Machine the highest index plus one, so deleting the
newest Machine handed its name to its replacement. The new names always pass
the control-plane hostname rule above: dots in the `KairosControlPlane` name
become dashes, and a name longer than 57 characters is shortened. See
[HIGH_AVAILABILITY.md — Control-plane Machine names](HIGH_AVAILABILITY.md#control-plane-machine-names).

There is no action to take on the upgrade:

- Existing Machines keep their names until they are replaced, and a control
  plane can have both kinds of name at once.
- The controller orders control-plane Machines by creation time, never by
  name, so which Machine is the init node and which one a scale-down removes
  is unchanged.

Update anything of your own that expects a numbered name, such as scripts that
look up `<kcp-name>-0`, dashboards, or alert rules. Find a cluster's
control-plane Machines by label instead:

```bash
kubectl get machines -n <cluster-namespace> \
  -l cluster.x-k8s.io/cluster-name=<cluster>,cluster.x-k8s.io/control-plane \
  --sort-by=.metadata.creationTimestamp
```

A failed control-plane Machine create now deletes the `KairosConfig` and
infrastructure Machine it made for that attempt; earlier releases left them
in place and reused them on the next attempt. A leftover `<kcp-name>-<n>`
`KairosConfig` from an earlier release that has no Machine is not adopted. You
can delete it.

## v0.1.5 → v0.2.0

Full release notes: [v0.2.0](release-notes/v0.2.0.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.2.0. `metadata.yaml` now lists the 0.2 series, with the same v1beta2
contract.

### Behaviour changes to expect

- **Node pushes need a management CA.** By default, nodes verify the
  management API against the controller's in-cluster CA. If nodes reach the
  management API through a load balancer or proxy that CA does not cover, set
  `KAIROS_MANAGEMENT_API_CA_FILE` on the bootstrap provider. Without a usable
  CA, a control-plane `KairosConfig` reports
  `BootstrapReady=False(ManagementCAUnavailable)` and no userdata is rendered.
  See [Node-to-management pushes are now TLS-verified](#node-to-management-pushes-are-now-tls-verified).
- **Nodes booted before the upgrade** keep their old bootstrap data. Their next
  push is refused once (403) because their Role was narrowed; they pick up the
  new behaviour when they are replaced. See
  [Node-push RBAC narrows to patch-only, and the push target moves to a staging Secret](#node-push-rbac-narrows-to-patch-only-and-the-push-target-moves-to-a-staging-secret).
- **Existing `<cluster>-kubeconfig` Secrets are revalidated**, and rebuilt or
  left in place as described in
  [Kubeconfig Secrets are adopted and canonicalized](#kubeconfig-secrets-are-adopted-and-canonicalized).
- **Control-plane workload operations wait for the CA pin**, including the k0s
  etcd leave and join-token issuance. The first reconcile after the upgrade may
  requeue once.
- **kubeadm workers** (new in this release) refuse a control plane whose
  kubeconfig uses file paths, exec or auth-provider plugins, or several
  contexts. `KubeadmControlPlane` and Kamaji publish self-contained
  kubeconfigs and are unaffected.

## v0.1.4 → v0.1.5

Full release notes: [v0.1.5](release-notes/v0.1.5.md). Upgrade with
`clusterctl upgrade` (both providers), or re-apply the flat manifest for
v0.1.5.

- **Nodes keep the bootstrap data they were created with.** The API
  certificate SAN fix (#163), the kube-vip change (#182) and the
  etcd-leave responder change (#183) reach only control-plane members created
  after the upgrade, for example by a rollout. The control-plane changes
  (#166, #181) apply at once. On a k0s HA cluster created with v0.1.4 or
  earlier, replace the joiners before the first control-plane node; see
  [HIGH_AVAILABILITY.md](HIGH_AVAILABILITY.md#fixed-in-v015-k0s-ha-rollouts-on-clusters-created-with-v014-or-earlier).
- **A Machine already stuck in `Deleting`** at the etcd-leave hook recovers
  after the upgrade. On members created before v0.1.5, Cluster API's own drain
  can still wait on the old VIP holder. If the Machine stays at
  `DrainingNode`, set `KairosControlPlane.spec.machineTemplate.nodeDrainTimeout`
  (for example `2m`); if it then waits at volume detach, set
  `spec.deletion.nodeVolumeDetachTimeoutSeconds` (for example `60`) on that
  Machine.
- **A joining member stuck on an old token** (Machine `Provisioned`, no Node)
  does not recover on its own: delete that Machine, and a new one gets a token
  from the control plane.
- **kube-vip reaches the API server on loopback.** Members created after the
  upgrade need the API server listening on `127.0.0.1:6443`, which is the k0s
  and k3s default. A custom API server port, or a bind address that excludes
  loopback, leaves the VIP down.
- **The first rollout after the upgrade** can restart kube-vip a few times
  while old and new members disagree on its spec. Each restart is a VIP
  failover of a few seconds.
- First control-plane nodes created by v0.1.4 or earlier keep a leftover
  `/tmp/kairos-jointoken-push.log`. It is no longer used and can be deleted.

## v0.1.3 → v0.1.4

Full release notes: [v0.1.4](release-notes/v0.1.4.md).

No CRD schema change: the CRDs differ from v0.1.3 only in field descriptions.
There is one check to run first.

### Before upgrading: references to another namespace

v0.1.4 rejects references to another namespace (#119):
- the Secret references on `KairosConfig`: `userPasswordSecretRef`,
  `workerTokenSecretRef`, `k3sTokenSecretRef` and
  `controlPlaneJoinTokenSecretRef`;
- `KairosControlPlane.spec.machineTemplate.infrastructureRef`.

After the upgrade:
- an update to an object that still carries such a reference is rejected;
- a `KairosConfig` stamped from a `KairosConfigTemplate` that carries one is
  rejected when Cluster API creates it, which stalls that MachineDeployment's
  scale-up.

Both commands print nothing when there is nothing to fix:

```bash
kubectl get kairosconfigs,kairosconfigtemplates -A -o json | jq -r '
  .items[] | . as $o
  | ($o.spec.template.spec // $o.spec) as $s
  | ("userPasswordSecretRef", "workerTokenSecretRef", "k3sTokenSecretRef", "controlPlaneJoinTokenSecretRef") as $f
  | ($s[$f].namespace // "") as $ns
  | select($ns != "" and $ns != $o.metadata.namespace)
  | "\($o.kind) \($o.metadata.namespace)/\($o.metadata.name): \($f) -> \($ns)"'

kubectl get kairoscontrolplanes -A -o json | jq -r '
  .items[]
  | (.spec.machineTemplate.infrastructureRef.namespace // "") as $ns
  | select($ns != "" and $ns != .metadata.namespace)
  | "KairosControlPlane \(.metadata.namespace)/\(.metadata.name): machineTemplate.infrastructureRef -> \($ns)"'
```

For each line printed, copy the Secret or template into the object's own
namespace. Then point the reference at that copy, or clear its `namespace`.
`tokenSecretRef` is not affected, because the controller has always ignored
its namespace.

### If your `clusterctl.yaml` uses `releases/latest/download/`

Drop the `download/` segment. A `clusterctl` provider `url` has the form
`https://github.com/kairos-io/cluster-api-provider-kairos/releases/latest/bootstrap-components.yaml`,
or `releases/<tag>/...` to pin a version. The `download/` form works only until
`clusterctl` falls back to the GitHub API, for example on a rate-limited or
proxied network. See [INSTALL.md](INSTALL.md).

### Upgrade

`clusterctl upgrade`, or re-applying the flat manifest, is enough:

```bash
kubectl apply -f https://github.com/kairos-io/cluster-api-provider-kairos/releases/download/v0.1.4/kairos-capi-provider.yaml
```

Under `clusterctl`, the control-plane provider's role gains `get` on
`kubevirt.io/virtualmachineinstances`. That role change is what lets a CAPK
cluster installed with `clusterctl` become reachable.

### Behaviour changes to expect

- **Single-node control planes** are no longer rolled out by replacement. A
  `spec.version` change leaves the Machine alone, and `MachinesUpToDate`
  reports `False` with reason `SingleNodeRolloutUnsupported`. On v0.1.3 that
  change replaced the only control plane with an empty cluster.
- **HA rollouts** remove an outdated Machine only after every up-to-date
  Machine has joined, with one membership change in flight at a time.
  Expect them to take longer.
- **`machineTemplate.nodeDrainTimeout`**, if you set it, now bounds the drain
  of control-plane Machines, existing ones included. On v0.1.3 it was
  ignored.
- **`machineTemplate.metadata`** is now applied to the `Machine` as well as
  the infrastructure machine, existing Machines included. Labels in Cluster
  API's synced domains (`node-role.kubernetes.io/*`,
  `node-restriction.kubernetes.io/*`, `*.node.cluster.x-k8s.io/*`) then reach
  the Node. Removing a key from the template does not remove it from
  Machines that already carry it.
- **Pause:** a paused Cluster stops both controllers, and holds a
  `KairosControlPlane` deletion until it is unpaused.
- **Templates are owned by the Cluster.** On its first reconcile after the
  upgrade, each `KairosControlPlane` adds the Cluster as an owner of the two
  templates it references: the infrastructure machine template and the
  `KairosConfigTemplate`. This is what lets `clusterctl move` carry them.
  Kubernetes deletes an object once all of its owners are gone, so deleting
  the last Cluster that owns a template now deletes the template too. This
  matches upstream `KubeadmControlPlane`. A template shared by several
  Clusters stays until the last of them is deleted. If you delete a Cluster
  and expect its templates to remain, for example to re-create the Cluster
  from the same manifests, apply the templates again as well.
- **`caCertHashes` or `caCertSecretRef`:** setting either returns an
  admission warning. Neither has ever had an effect.

### Nothing to do about the Go update

The image is built with Go 1.26.9, which fixes thirteen Go standard-library
advisories, eight of them in `net/http` and HTTP/2. Pulling the new image is
the whole change. The [release notes](release-notes/v0.1.4.md#security) list
each advisory.

---

## v0.1.2 → v0.1.3

Full release notes: [v0.1.3](release-notes/v0.1.3.md).

No CRD changes, no API changes, and no migration steps. A `clusterctl upgrade`,
or re-applying the flat manifest, is enough:

```bash
kubectl apply -f https://github.com/kairos-io/cluster-api-provider-kairos/releases/download/v0.1.3/kairos-capi-provider.yaml
```

### One new waiting state to expect

A `KairosConfig` now waits for its `Cluster` to report
`status.initialization.infrastructureProvisioned` before rendering bootstrap
data, and a control-plane config additionally waits for a usable
`Cluster.spec.controlPlaneEndpoint`. While waiting, `Ready`, `BootstrapReady`
and `DataSecretAvailable` are `False` with reason
`WaitingForClusterInfrastructure` at severity `Info`.

During normal provisioning this clears within seconds and needs no action. It
exists because the control-plane endpoint is baked into the render and a node
installs from the first bootstrap Secret it is handed, so rendering early
produced a node that could never join — see the release notes for the full
sequence.

If a config stays in this state, the problem is upstream of it: the
infrastructure provider has not reported the cluster provisioned, or has
reported it without publishing `spec.controlPlaneEndpoint`. Inspect the
InfraCluster rather than the `KairosConfig`.

### Nothing to do about the scanning change

Trivy was replaced by OSV-Scanner and Dependabot by Renovate. Both are
repository-side CI and dependency tooling; neither affects an installed
provider or a workload cluster.

---

## v0.1.1 → v0.1.2

Full release notes: [v0.1.2](release-notes/v0.1.2.md).

No CRD changes, no API changes, and no migration steps. A `clusterctl upgrade`,
or re-applying the flat manifest, is enough:

```bash
kubectl apply -f https://github.com/kairos-io/cluster-api-provider-kairos/releases/download/v0.1.2/kairos-capi-provider.yaml
```

Two behaviour changes are worth knowing about before you next scale a control
plane.

### HA joiners are now created one at a time

A 3 or 5-replica control plane provisions its joiners serially rather than all
at once, because two concurrent `etcd member add` calls against a one-member
cluster break quorum and the cluster does not recover. Scale-up therefore takes
longer, and a joiner that never comes up now holds the next one back with a
visible reason on the `KairosControlPlane` instead of taking the cluster down.
See [High-Availability control planes](HIGH_AVAILABILITY.md#scale-up-joiners-are-created-one-at-a-time).

Nothing to do on upgrade; existing clusters are unaffected.

### CAPK k0s HA needs an image start gate

This is not new in v0.1.2, but it is newly documented, and it is the reason a
CAPK k0s HA control plane can fail in a way nothing surfaces. The image must
stop k0s starting during the install boot. See
[the CAPK quickstart](QUICKSTART_CAPK.md#k0s-ha-the-image-start-gate) for the
mechanism, the failure signature, and how to verify your image has it. The fix
is image-side, so upgrading the provider does not supply it.

---

## v0.1.0-alpha.1 → v0.1.0-alpha.2

### Credential migration: default credentials removed

Alpha-2 removes the implicit `kairos:kairos` user/password and the
`PasswordAuthentication yes` SSH setting. The validating webhook now **rejects**
any `KairosConfig` or `KairosConfigTemplate` that carries no credential.

**Before upgrading, add a credential to every `KairosConfig` and
`KairosConfigTemplate` in your management cluster.** Recommended approach:

1. Create the user-password Secret if it does not exist:
   ```bash
   kubectl create secret generic kairos-user-password \
     --from-literal=password=$(openssl rand -base64 32)
   ```

2. Edit each `KairosConfig` (or `KairosConfigTemplate`) to include at least
   one of:

   ```yaml
   spec:
     userPasswordSecretRef:
       name: kairos-user-password   # recommended
   # or:
     sshPublicKey: "ssh-rsa AAAA..."
   # or:
     githubUser: "your-github-username"
   ```

3. Apply the changes, then upgrade the provider:
   ```bash
   kubectl apply -f https://github.com/kairos-io/cluster-api-provider-kairos/releases/download/v0.1.0-alpha.2/kairos-capi-provider.yaml
   ```

If you upgrade the provider first and then add credentials, any `KairosConfig`
admission that fires in the gap (for example from a Machine rollout) will be
rejected by the webhook.

---

### KD-12: KCP no longer writes `Cluster.Spec.ControlPlaneEndpoint`

Alpha-2 removes the two blocks in `updateClusterStatus` that wrote
`Cluster.Spec.ControlPlaneEndpoint` from Machine IP addresses (CAPV/CAPD) or
from the LoadBalancer Service Ingress IP (CAPK). `Cluster.Spec.ControlPlaneEndpoint`
is now written exclusively by CAPI core, which copies it from the infra-cluster's
own `Spec.ControlPlaneEndpoint`. This is the behaviour the CAPI v1beta2 contract
requires.

| Cluster state at upgrade | Behaviour after KD-12 | Operator action |
|---|---|---|
| Healthy cluster, `Cluster.Spec.ControlPlaneEndpoint` already populated | No change. The endpoint is preserved; the KCP controller stops overwriting it. CAPI core is now the sole writer, which is byte-identical to what KCP was writing. | None. |
| Mid-provisioning cluster, infra provider has already populated `<Infra>Cluster.Spec.ControlPlaneEndpoint` | CAPI core copies it on its next reconcile; everything proceeds. | None. |
| CAPV / CAPD / CAPK cluster whose `<Infra>Cluster.Spec.ControlPlaneEndpoint` (CAPV/CAPD) or `KubevirtCluster.Spec.ControlPlaneServiceTemplate` (CAPK) is unset — including any cluster that relied on KCP auto-discovering the endpoint from Machine IPs | `Cluster.Spec.ControlPlaneEndpoint` stays empty. KCP stalls with `KairosControlPlane.Status.Conditions[Available].Reason=WaitingForInfrastructureControlPlaneEndpoint`. | Set `VSphereCluster.Spec.ControlPlaneEndpoint` (CAPV), `DockerCluster.Spec.ControlPlaneEndpoint` (CAPD), or supply a LoadBalancer IP via the sample's `Cluster.spec.controlPlaneEndpoint` placeholder (CAPK) per the upstream provider's contract. For an in-flight cluster: `kubectl edit cluster <name>` and set `spec.controlPlaneEndpoint.host` and `spec.controlPlaneEndpoint.port` directly. CAPI core does not overwrite a populated value. |

No CRD changes in this release for KD-12. The new condition Reason
(`WaitingForInfrastructureControlPlaneEndpoint`) is additive — clients
that treat unknown Reasons as opaque strings are unaffected.

---

### KD-3b: SSH eliminated from controller normal operation

Alpha-2 removes synchronous SSH from the controller's hot path.
The bootstrap controller now writes a `push_kubeconfig()` shell function into
every control-plane node's cloud-config. After k0s/k3s starts, the **node**
POSTs its workload kubeconfig back to a Secret in the management cluster using
a short-lived Bearer token. The control-plane controller waits for that Secret
via a label-filtered watch.

| State at upgrade | What happens | User action |
|---|---|---|
| CAPK control-plane healthy, kubeconfig Secret present | No change. New Secrets created during a rollout get the new `cluster.x-k8s.io/cluster-name` label and `controllers.cluster.x-k8s.io/kubeconfig-source: node-push` annotation. Existing Secrets do not, but the controller's existing-Secret check uses Get-by-name and still works. | None. |
| CAPK control-plane mid-bootstrap (Secret not yet pushed) | Controller renders a NEW bootstrap Secret on next reconcile. The node, when it comes up, uses the new template's push payload. | None unless a rollout is needed for unrelated reasons. |
| CAPV control-plane healthy, kubeconfig Secret present (was SSH-fetched in alpha-1) | Controller's existing-Secret check still passes. Cluster keeps working. | None. |
| CAPV control-plane mid-bootstrap | **Old KairosConfig has no push block.** Controller's SSH path is GONE. The node will never push; the controller will never SSH. The cluster will sit indefinitely on `KubeconfigReadyCondition=False(WaitingForNodePush)`. | **Required**: delete the KairosConfig (or trigger a KCP rollout) so the bootstrap controller renders a new userdata with the push block. CAPV will create a new VM with new userdata. |
| Air-gapped CAPV control-plane (no network reachability from VM to management cluster API server) | Cluster stuck on `KubeconfigReadyCondition=False(WaitingForNodePush)` indefinitely; condition severity transitions Info → Warning after 10 minutes. | Enable `Spec.SSHFallback`: (1) create a `kubernetes.io/ssh-auth` Secret with an `ssh-privatekey` key in the cluster's namespace; (2) create an Opaque Secret with a `known_hosts` key containing the node's SSH host-key lines; (3) set `spec.sshFallback.enabled: true`, `spec.sshFallback.identitySecretRef.name`, and `spec.sshFallback.knownHostsSecretRef.name` on the `KairosControlPlane`; (4) leave `spec.sshFallback.activateAfter` at the default `15m` unless you have a reason to change it. The fallback fires after `activateAfter` elapses from `KubeconfigReadyCondition` first becoming `False(WaitingForNodePush)`. See [Air-gapped fallback (SSHFallback)](QUICKSTART_CAPV.md#air-gapped-fallback-sshfallback) for worked examples. Or open a network path from the VM to `<management-cluster-api-server-host>:6443`. |
| Bootstrap Secret rendered before alpha-2 (no post-bootstrap providerID service block in the cloud-config) | Controller no longer patches `Node.Spec.ProviderID` (PR-8 deleted `ensureProviderIDOnNodes`). The old Secret also has no in-node patch script. `Node.Spec.ProviderID` stays empty → CAPI Machine controller cannot match the NodeRef → Machine stays `NodeNotFound`. | **Required**: trigger a KCP rollout (or delete the KairosConfig) so the bootstrap controller re-renders the Secret with the alpha-2 template, which includes the post-bootstrap providerID service. |

### KD-3b part 2: Node.Spec.ProviderID is now set exclusively in-VM

PR-8 deletes `ensureProviderIDOnNodes` — the management-controller helper
that patched `Node.Spec.ProviderID` from outside the VM. That function was
the last piece of controller-side synchronous workload-cluster I/O (KD-10).

The in-VM cloud-config now owns `Node.Spec.ProviderID` exclusively:

- **k3s (CAPV and CAPK)**: kubelet receives `--kubelet-arg=provider-id=<value>`
  at startup via a `config.yaml.d/90-provider-id.yaml` drop-in written by a
  systemd `ExecStartPre` unit. A DMI-based discovery script runs when the
  providerID was not known at cloud-config render time (first-boot race).
- **k0s (CAPV and CAPK)**: a post-bootstrap systemd service patches
  `Node.Spec.ProviderID` using the local `/var/lib/k0s/pki/admin.conf`
  after k0s starts, retrying 30 times at 5-second intervals. When ProviderID
  is empty at render time the patch is deferred to the next reconcile cycle,
  which re-renders the Secret with the correct value.

**For most operators this is a no-op.** If `Node.Spec.ProviderID` was already
set (alpha-1 or alpha-2 healthy clusters), the in-VM scripts either write the
same value idempotently (k3s) or skip the patch because the Node field is
already populated (k0s, which treats a non-empty providerID as immutable).

**If you maintain a fork or derivative that re-added `ensureProviderIDOnNodes`
between PR-7 and PR-8:** that helper is gone from the upstream source; the
code will not compile. Remove the derivative — the in-VM scripts cover the
same contract without management-cluster Node access.

To diagnose a stuck `Node.Spec.ProviderID` after PR-8, inspect the VM journal
rather than controller logs:

```bash
# On the workload node (k0s):
journalctl -u kairos-k0s-post-bootstrap --no-pager

# On the workload node (k3s):
journalctl -u kairos-k3s-post-bootstrap --no-pager
```

### Network reachability requirement

CAPV (and future non-CAPK infrastructure) VMs must reach the management
cluster's API server URL. Verify from a workload node before deploying:

```bash
curl -k https://<mgmt-api-server-host>:6443/api
```

For air-gapped or strictly-segmented network environments, enable
`Spec.SSHFallback` on the `KairosControlPlane`. See
[Air-gapped fallback (SSHFallback)](QUICKSTART_CAPV.md#air-gapped-fallback-sshfallback)
for the full operator procedure.

---

## v0.1.0-alpha.2 → v0.1.0-beta.1

Full release notes: [v0.1.0-beta.1](release-notes/v0.1.0-beta.1.md).

### Management cluster CAPI core must be v1.13.3+

This provider's dependency on `sigs.k8s.io/cluster-api` moves from v1.8 to
v1.13.3, adopting the v1beta2 contract-versioned object-reference model
(`ContractVersionedObjectReference` / `MachineNodeReference`) in place of
v1beta1 pointer-based references (commit `736aeb3`, ADR 0006).

**Required operator action:** upgrade the management cluster's Cluster API
core to v1.13.3 or later before upgrading this provider:

```bash
kubectl apply -f https://github.com/kubernetes-sigs/cluster-api/releases/download/v1.13.3/cluster-api-components.yaml
```

**Deploy this provider's CRDs via kustomize or clusterctl, not raw `kubectl
apply -f config/crd/bases/`.** The CRDs must carry the
`cluster.x-k8s.io/v1beta2: v1beta2` contract label (applied by
`config/crd/kustomization.yaml`) or CAPI core cannot resolve this provider's
object references — the Machine owner reference is never set on
`KairosConfig` and bootstrap data never renders. `make deploy`, the
published `kairos-capi-provider.yaml`, and `clusterctl` all apply this
label correctly.

### RBAC addition: `customresourcedefinitions` read (commit `b31083f`)

The controller's ClusterRole gained `get;list;watch` on
`customresourcedefinitions.apiextensions.k8s.io`, required by
`external.GetObjectFromContractVersionedRef` to resolve which API version
satisfies the v1beta2 contract for a given object reference. Without this
rule, every infra-object read is `Forbidden` and no Machines are created —
this only surfaces against a real API server (envtest's fake client does
not enforce RBAC), so it is easy to miss if you manage RBAC separately from
the shipped manifest. Included in the release manifest; if you maintain a
hand-rolled RBAC configuration, add this rule before upgrading.

### `KairosControlPlane.spec.machineTemplate.metadata` is now a pointer (commit `58bc284`)

The field changed from a value type to `*clusterv1.ObjectMeta` so an empty
value is omitted from the API payload instead of round-tripping as `{}`.
CAPI v1beta2's `ObjectMeta` schema requires `MinProperties=1`; the
value-type field previously caused every KCP reconcile against a real API
server to be rejected by schema validation. **No operator action required**
unless you have external tooling that constructs `KairosControlPlane`
objects programmatically and depends on the Go field being a value type —
the YAML shape (including an explicit `metadata: {}`) is unaffected.

### `KairosControlPlane.spec.replicas` now accepts `3` and `5` (HA)

Previously only `1` was accepted. `replicas: 3` or `5` now provisions a
multi-node control plane; even counts and values above `5` are
webhook-rejected. Existing `replicas: 1` deployments are unaffected. See
[docs/HIGH_AVAILABILITY.md](HIGH_AVAILABILITY.md)
for the new HA fields (`spec.ha.vip`, provider-specific endpoint mechanism)
and the [HA sample manifests](../config/samples/) for CAPK, CAPV, and CAPM3.

**No in-place single-node-to-HA conversion.** To move an existing
single-node cluster to HA, provision a new HA cluster rather than editing
`spec.replicas` on a running single-node `KairosControlPlane`.

---

## v0.1.0-beta.1 → v0.1.0-beta.2

Full release notes: [v0.1.0-beta.2](release-notes/v0.1.0-beta.2.md).

This release adds a second, `clusterctl`-native install path (ADR 0007) and
bumps the required CAPI core version. Neither change force-migrates an
existing install.

### If you stay on the flat manifest: no action required

`kairos-capi-provider.yaml` keeps the same namespace (`kairos-capi-system`)
and provider label (`cluster.x-k8s.io/provider: kairos`) it has always had.
Upgrade in place with the usual `kubectl apply`:

```bash
kubectl apply -f https://github.com/kairos-io/cluster-api-provider-kairos/releases/download/v0.1.0-beta.2/kairos-capi-provider.yaml
```

### If you want to move to `clusterctl`: not an in-place upgrade

The `clusterctl` providers use different namespaces and provider labels
than the flat manifest, and `Deployment.spec.selector` /
`ClusterRoleBinding.roleRef` are immutable, so moving to `clusterctl` is an
uninstall-old / install-new operation, not a re-apply. See
[Moving from the flat install to clusterctl packaging](#moving-from-the-flat-install-to-clusterctl-packaging)
below for the full procedure and the namespace/label comparison table.

### CAPI core v1.13.4 required

The management-side CAPI dependency moves from v1.13.3 to v1.13.4, a
low-risk patch release — `controller-runtime` (v0.23.3) and `k8s.io/*`
(v0.35.4) are unchanged. Upgrade the management cluster's Cluster API core
to v1.13.4 or later before upgrading this provider:

```bash
kubectl apply -f https://github.com/kubernetes-sigs/cluster-api/releases/download/v1.13.4/cluster-api-components.yaml
```

---

## Moving from the flat install to clusterctl packaging

Full design: ADR 0007 (maintained in the repository's internal decision records).

This provider now also ships as two `clusterctl` providers (see
[docs/INSTALL.md: Path 1](INSTALL.md#path-1---clusterctl-recommended)),
alongside the existing flat, `kubectl apply` manifest (Path 2). **If you are
staying on the flat manifest, no action is required**: `kairos-capi-provider.yaml`
keeps the same namespace (`kairos-capi-system`) and provider label
(`cluster.x-k8s.io/provider: kairos`) as before.

**If you want to move an existing flat installation to `clusterctl`**, treat
it as an uninstall-old / install-new operation, not an in-place re-apply:

| | Flat install (unchanged) | clusterctl providers (new) |
| --- | --- | --- |
| Namespace | `kairos-capi-system` | `capi-kairos-bootstrap-system` (bootstrap), `capi-kairos-control-plane-system` (control plane) |
| `cluster.x-k8s.io/provider` label | `kairos` | `bootstrap-kairos-io`, `control-plane-kairos-io` |

`Deployment.spec.selector` and `ClusterRoleBinding.roleRef` are immutable, and
the namespaces differ, so applying the clusterctl components over an existing
flat install (or the reverse) does not update it in place. It creates a
second, independent set of controllers and webhooks watching the same CRDs.
This is unsupported; see
[docs/INSTALL.md: the two paths are mutually exclusive](INSTALL.md#path-1-and-path-2-are-mutually-exclusive).

To migrate:

1. Uninstall the flat manifest:
   ```bash
   kubectl delete -f https://github.com/kairos-io/cluster-api-provider-kairos/releases/download/v0.1.0-beta.1/kairos-capi-provider.yaml
   ```
2. Confirm no stale webhook configurations remain (see the re-install note in
   [docs/INSTALL.md: Path 2 Uninstall](INSTALL.md#uninstall-1)):
   ```bash
   kubectl get mutatingwebhookconfigurations,validatingwebhookconfigurations | grep kairos
   ```
3. Install via `clusterctl` per
   [docs/INSTALL.md: Path 1](INSTALL.md#path-1---clusterctl-recommended).

Existing `KairosConfig`, `KairosConfigTemplate`, `KairosControlPlane`, and
`KairosControlPlaneTemplate` objects, and the CRDs themselves, are unaffected
by the migration: only the controller Deployments, RBAC, webhook
configurations, and their owning namespace/label change. Machines already
provisioned keep running; reconciliation resumes once the new controllers
start.

### CA injection no longer needs a post-install script

`hack/post-install-webhook-ca-injection.sh` is gone. Webhook CA injection is
handled entirely by cert-manager's standard `cert-manager.io/inject-ca-from`
annotation on each `MutatingWebhookConfiguration` /
`ValidatingWebhookConfiguration`, wired per namespace by kustomize (KD-1).
There is no post-install CA-injection step on any install path (`clusterctl`
or flat manifest). If you have automation that runs the old script, remove
that step.

---

## Kubeconfig Secrets are adopted and canonicalized

The control-plane controller now rebuilds the content of every
`<cluster>-kubeconfig` Secret it manages into a single canonical form before
publishing it, rather than keeping whatever was last written to it. See
[API_REFERENCE.md — KubeconfigReady condition](API_REFERENCE.md#kubeconfigready-condition)
for the reasons this surfaces on `KairosControlPlane.status.conditions` and
the two annotations that control the certificate-authority pin.

**Adoption.** A pre-existing `<cluster>-kubeconfig` Secret that is not yet
controlled by the `KairosControlPlane` is adopted automatically the first
time the controller observes it, provided it was created no earlier than the
`Cluster` object and carries the `cluster.x-k8s.io/cluster-name` label.
Adoption rewrites the Secret's content into the canonical form described
below and sets the `KairosControlPlane` as its controller; a Secret that
cannot be adopted is left untouched and reported as
`KubeconfigSecretNotOwned`, naming the object to delete so the controller can
publish its own.

**Context and user names change.** The canonical form always names its
`context` and `user` entries `<cluster>-admin@<cluster>` and
`<cluster>-admin`, regardless of what a node originally wrote. This is
visible in `clusterctl get kubeconfig <cluster>` and in any kubeconfig
extracted with:

```bash
kubectl get secret <cluster>-kubeconfig -n <cluster-namespace> \
  -o jsonpath='{.data.value}' | base64 -d
```

`kubectl --kubeconfig=<file> get nodes` and similar commands are unaffected —
they select whichever context the file marks `current-context`, and the
sanitizer sets that correctly. Automation that instead greps or hardcodes a
specific context/user name from a previously-fetched kubeconfig should expect
the new name after this Secret is next rewritten.

---

## Node-push RBAC narrows to patch-only, and the push target moves to a staging Secret

Control-plane nodes now publish their kubeconfig by PATCHing only the `value`
key of a controller-owned staging Secret, `<cluster>-kubeconfig-push`, instead
of writing the contract Secret `<cluster>-kubeconfig` directly. The control
plane is the contract Secret's sole writer; see
[API_REFERENCE.md — KubeconfigReady condition](API_REFERENCE.md#kubeconfigready-condition).
Operators do not create or edit the staging Secret.

Matching this, the per-cluster node ServiceAccount's Role is narrowed to
`patch` on two named Secrets (the staging kubeconfig and the HA etcd-status
Secret) with no `create`, `get`, or `update` verb. The HA join-token Secret is
written only by the control plane, so nodes have no access to it.

**On upgrade, a startup migrator narrows any existing per-cluster node-push
Role to this reduced rule set automatically**, the moment the new controller
manager takes leadership. It only ever removes permissions from a Role it
recognizes as its own (by owner and name) — it never widens a rule, and it
never fails manager startup. No operator action is required.

**A control-plane node whose bootstrap data was rendered before the upgrade**
still runs its old push script, which targets the contract Secret directly
with the old verbs. Once the migrator has run, that request is rejected with
HTTP 403. This is expected, not an error: the push is a best-effort, one-shot
step that logs a warning and does not block or retry bootstrap, and the
contract Secret's correctness does not depend on that push succeeding. The
warning clears the next time the affected control-plane Machine is replaced
or rolled, which re-renders its bootstrap data with the current, patch-only
push script.

**A control-plane `KairosConfig`'s bootstrap rendering now also waits** for
the `KairosControlPlane` to create and own the staging Secret before handing
a node a push token, reported as `BootstrapReady=False(WaitingForKubeconfigPushTarget)`
at severity `Info`. This clears on its own, typically within one reconcile;
see [API_REFERENCE.md — Waiting for the kubeconfig push target](API_REFERENCE.md#waiting-for-the-kubeconfig-push-target).

---

## Node-to-management pushes are now TLS-verified

Every management-API call a node makes as part of node-push — the
kubeconfig-to-staging PATCH, the etcd-status PATCH, and
the CAPK k0s VMI SAN-detection GET — now runs `curl --cacert` against the
management API server's certificate authority, with TLS verification on and
no insecure fallback anywhere in the templates. The bearer token is also no
longer readable from curl's argv or a world-readable script: it is written to
a 0600 curl config file inside a 0700 directory, and the post-bootstrap
scripts that carry it are now `0700` rather than `0755`. None of this needs
any operator action to keep working — it is the same push, verified.

**The CA a node verifies against comes from the controller, not the node.**
By default the controller renders its own in-cluster trust root — the
management API server's CA, resolved once at manager startup. **If the
management endpoint's serving certificate is not signed by that CA** — for
example, when `KAIROS_MANAGEMENT_API_OVERRIDE` points at a load balancer or
proxy with its own certificate — the node-push fails its TLS check. Set
`KAIROS_MANAGEMENT_API_CA_FILE` on the controller Deployment to the correct
CA (a PEM file path or an inline PEM) and restart the manager. See
[INSTALL.md — Management API TLS verification and the CA source](INSTALL.md#management-api-tls-verification-and-the-ca-source).

**The manager now fails fast at startup** if node-push is enabled (a
management URL is configured) and no CA can be resolved from either source —
it does not start with an unverifiable push configured. If a control-plane
`KairosConfig` instead reports `BootstrapReady=False(ManagementCAUnavailable)`
on an already-running manager, see
[API_REFERENCE.md — Management API CA unavailable](API_REFERENCE.md#management-api-ca-unavailable).
