# cub-eks-cp design

`cub-eks-cp` manages AWS EKS clusters as data: Crossplane managed resources stored as ConfigHub
Units, across a fleet of cluster Spaces. This document explains what the tool is for, the model it
uses, how each command behaves and why, and what is still to be built. The
[README](../README.md) covers installing and running it.

## 1. Goal

Give teams, and the agents working for them, a way to create, upgrade, scale and govern a fleet of
EKS clusters by editing a versioned source of record, using **Crossplane managed resources** as the
substrate instead of a bespoke config file with CloudFormation as output.

The command shape is deliberately eksctl's: `create cluster`, `upgrade cluster`, `scale nodegroup`,
`create addon`. The substrate is not. eksctl is a generator plus an imperative executor: its
`ClusterConfig` is an input to a one-shot run, not the record of what exists, and the real state
lives in CloudFormation stacks it changes underneath you. Crossplane inverts that: the managed
resource *is* the desired state, continuously reconciled. ConfigHub adds what neither has: that
desired state is queryable, diffable, promotable and gated across a whole fleet.

So three layers compose:

- **eksctl** contributes the *verbs*, the operational vocabulary platform teams already have.
- **Crossplane** contributes the *nouns*, declarative and continuously reconciled.
- **ConfigHub** contributes the *record*: versioned, fleet-queryable, promotable, gated.

The two operations eksctl treats as one-cluster imperative commands become ordinary ConfigHub
operations: **a control-plane upgrade becomes a promotion** (dev → staging → every prod region,
preserving each variant's overrides), and **a node group scale becomes a Unit mutation** with a diff
and a revision.

**Scope** is one EKS cluster's full envelope as ConfigHub Units: the `eks` control plane, node
capacity (EKS Auto Mode by default, §4.2), addons, access entries and pod identity, plus the `ec2`
network (VPC, subnets, NAT, route tables, security groups) and the `iam` roles the cluster needs. Out
of scope: AWS services other than these, other clouds (§10), and in-cluster day-2 operations that
are inherently imperative, such as drain and cordon (§8).

## 2. What this adds over eksctl, raw Crossplane and Terraform

### 2.1 Prior art

| Approach | Mechanism | Limit, for this purpose |
| --- | --- | --- |
| **eksctl** | `ClusterConfig` (`eksctl.io/v1alpha5`) → CloudFormation stacks + direct EKS API calls | The config file is an *input*, not a record. State lives in CloudFormation. One cluster per invocation. |
| **Raw Crossplane** (provider-upjet-aws) | Managed resources applied to a management cluster; continuous reconciliation | Correct desired state, but no source of record above the cluster: the managed resources are whatever was last applied to the management cluster. No fleet query, no promotion, no gate. |
| **Terraform / OpenTofu** | HCL → state file → AWS API | The state file is the record, but it is not queryable as configuration, and modules reintroduce templating. Plan/apply is a run, not a revision. |
| **EKS Blueprints / CDK** | Higher-level generators over CloudFormation or Terraform | Generators; the same limit as eksctl. The output is not the record. |

### 2.2 Three things eksctl cannot do

1. **Ask questions of the fleet.** "Which of my 40 clusters are still on 1.32?" "Do every prod
   region's clusters run the same addons at the same versions?" These are questions about a set of
   clusters' source of record, which eksctl does not hold: its record is per-cluster CloudFormation.
   Here they are `versions` and `findings` (§5).
2. **Upgrade as promotion.** eksctl `upgrade cluster` is an imperative call against one cluster.
   With the version in a Unit, upgrading dev and then carrying it forward is ConfigHub's ordinary
   promotion, the same mechanism as an image tag bump, applied to a control plane.
3. **Reproduce.** eksctl picks availability zones at random on each invocation, so the same config
   does not yield the same infrastructure. Here the Units pin the zones, and generation is
   deterministic (§6.1).

eksctl's owned/unowned distinction, whether it created the cluster's CloudFormation stack, forces
CloudFormation-compatible cluster names and makes `create nodegroup` on an unowned cluster demand an
explicit VPC, subnets and security group. It is an artifact of the substrate. In Crossplane it
reduces to the `crossplane.io/external-name` annotation plus `managementPolicies: [Observe]`, and
`cub-eks-cp` does not replicate it (§4.5).

### 2.3 The failure mode the design is built around

Terraform, on a change to a field marked `ForceNew`, destroys and recreates the resource.
**Crossplane does not.** upjet's `assertNoForceNew` walks the computed diff and stops at the first
attribute that requires replacement:

```go
if err := n.assertNoForceNew(); err != nil {
    return managed.ExternalUpdate{}, errors.Wrap(err,
        "refuse to update the external resource because the following update requires replacing it")
}
```

The managed resource goes `Synced=False` with a message such as `cannot change the value of the
argument "instance_types.0" from "m6i.large" to "m6i.xlarge"`, the update is retried every poll
interval, and **the AWS resource is never touched**. This is upstream's settled position
([upjet#78](https://github.com/crossplane/upjet/issues/78)): Crossplane never deletes a resource
because of a `forProvider` change.

So the hazard under a source of record is not that an innocent-looking edit destroys production
compute. It is the inverse, and for a config-as-data system it is worse:

> The Unit is edited. A revision is committed with a clean diff. The release succeeds. **And nothing
> happens, permanently.** The record and reality have silently diverged, and the only evidence is a
> condition message on a managed resource in a management cluster nobody is watching.

Every signal (the diff, the revision, the successful release) reads as success. This drives three
parts of the tool: the **change-impact classifier** behind `plan` (§5.2), which every write command
also runs on its own edit; the server-side **`vet-disruption` check**, which grades the same
changes the same way (§7.2); and **blue/green node group replacement** (§6.4), which turns an impossible in-place
edit into a legal create.

The principle everything downstream depends on: **for a Crossplane managed resource, ForceNew fields
are identity, not configuration.** Changing one is not an edit; it is a different resource.

## 3. How this differs from cub-manage

[cub-manage](https://github.com/confighub/cub-manage) manages the Kubernetes configuration that runs
on clusters, and `cub-eks-cp` follows its conventions: snapshot → engine → findings → config-as-data
fixes → fleet edits → guardrails. Four things differ.

1. **The resources are not Kubernetes workload config.** cub-manage parses `apps/v1` and `v1` types
   with typed structs. Here the engine reads arbitrary custom resources by path; there are no typed
   structs, and every edit is a path edit.
2. **Intent versus reality is two hops away.** Unit → managed resource in the management cluster →
   `status.atProvider` → AWS. The `Synced` and `Ready` conditions on the managed resource are the
   signal, and `Synced=False` is where every real diagnostic lands: reference-resolution failures,
   the ForceNew refusal, AWS API errors.
3. **A wedged reconcile is a failure with no analog.** "Committed, released and permanently inert"
   (§2.3) does not happen to workload config; a bad Deployment fails visibly.
4. **The blast radius is larger.** cub-manage's worst case is a broken container; a mistaken
   `replace-cluster` field is a production Kubernetes cluster. The safety model (§8) is heavier
   accordingly, and `plan` is a command rather than a flag.

## 4. Model

### 4.1 A cluster is a Space

Each cluster gets its own Space, labeled `Cluster`, `Region`, `Environment` and `Provider=aws`: a
variant of the base `create cluster` writes, in the base's Component
([Clusters as variants of a base](bases-and-variants.md)). Read commands identify a cluster by the Space's `Cluster` label, so `--cluster` is a server-side
filter on `Space.Labels.Cluster`; Units in a Space without the label are reported under `None`. That differs from
cub-manage, where a cluster is a Target: here the Units *describe* a cluster rather than deploy to
one.

Inside the Space there is **one managed resource per Unit**. Packing several resources into one
Unit would make a node group scale share a revision, a diff and a validation result with the control
plane.

### 4.2 EKS Auto Mode by default

Auto Mode removes the `NodeGroup` managed resource altogether, and with it the bootstrap node group,
a separately installed Karpenter, and the `desiredSize`-versus-autoscaler conflict that is currently
unfixable on the object-shaped API versions (§5.3). Managed node groups remain supported
(`--auto-mode=false`) and some workloads need them; they are not the default.

Whatever the mode, the generated control plane always sets `bootstrapSelfManagedAddons: false`. The
field is ForceNew and Auto Mode requires it to be false, so getting it wrong at creation makes Auto
Mode unreachable without replacing the cluster.

### 4.3 The management cluster is the Target

A cluster Space's Units are released to the Crossplane management cluster, which reconciles them
into AWS. The resulting EKS cluster can then be a Target for application Spaces, so the fleet's own
topology is configuration as data too.

Argo CD is the assumed delivery mechanism: it pulls the released Units from an OCI Target and syncs
them to the management cluster. Flux is a later variant (§9). Configuring Argo CD for Crossplane:

- **Annotation-based resource tracking** is required; label tracking breaks with Crossplane.
- **Health checks** ship with Argo CD for both groups (`_.crossplane.io` and `_.upbound.io`), mapping
  `Synced=False` to Degraded and `Ready=True` to Healthy. Adopt them rather than writing new ones.
- **Resolved references are written back into the spec.** References resolve once by default and the
  resolved value lands in `spec.forProvider`: a Unit with `subnetIdSelector` becomes, in the cluster,
  that selector plus a populated `subnetIds`. The write-back is a server-side apply under the field
  manager `managed.crossplane.io/api-simple-reference-resolver`, so Argo CD's
  `ignoreDifferences.managedFieldsManagers` can name it. It does not cover everything:
  late initialization and the external-name annotation are written by a plain update, with no
  dedicated field manager, and `managedFieldsManagers` does not apply when the field is absent from
  the desired manifest, which is exactly the resolved-reference case
  ([argo-cd#25110](https://github.com/argoproj/argo-cd/issues/25110)). Configure the manager anyway,
  and add `jsonPointers` for the resolved fields. Whether the write-back shows as drift at all may
  depend on server-side diff being enabled; check on a real cluster. ConfigHub's `cub k8s refresh`, as of
  v0.11.34, drops what the reference resolver and the provider write, so neither resolved references
  nor late-initialized fields read as drift there.

### 4.4 Provider and API version

The tool targets `crossplane-contrib/provider-upjet-aws` v2.6.x on the object-shaped
`eks.aws.upbound.io/v1beta2` API, not the deprecated list-shaped `v1beta1` and not the older native
`provider-aws`, which lacks access entries, pod identity and Auto Mode. Resources are addressed by
ConfigHub ResourceType, which is `group/version/Kind`: `eks.aws.upbound.io/v1beta2/Cluster`.

Namespaced Crossplane v2 resources (`.m.upbound.io`) are not generated (§9). The classifier
nevertheless grades them (§5.2), because out of scope for generation must not mean unprotected in
analysis.

### 4.5 No eksctl imperative surface

No drain, no kubeconfig writing, no `aws-auth` ConfigMap (access entries only), no CloudFormation
stacks, no owned/unowned distinction. Each absence is a simplification the substrate earns.

Making a new cluster a Target for application Spaces is not this tool's either: `cub cluster attach
<name> --provider eks` reads its credentials through `aws eks update-kubeconfig`, adds the caller's
access entry with `--grant-access`, installs Argo CD, and creates the cluster's Space and OCI Target.
`create cluster` prints that command as the step after the cluster is `ACTIVE`.

### 4.6 References and selectors everywhere, literal identifiers nowhere

Every cross-resource identifier in the generated Units is a `*Ref` or `*Selector`, never a literal
ARN, subnet ID or cluster name. The provider holds each managed resource at `Synced=False` until
what it references is ready, so the Units can be released in any order. A test checks the generated
YAML for literal identifier fields.

Two values cannot be referenced and must be supplied by the tool: the IRSA OIDC issuer, which exists
only in `Cluster.status`, and Auto Mode's `computeConfig.nodeRoleArn`, which the provider gives no
reference field
([provider-upjet-aws#1749](https://github.com/crossplane-contrib/provider-upjet-aws/issues/1749)).
`create cluster` writes `nodeRoleArn` as `confighubplaceholder` unless `--auto-node-role-arn` is
given, so `vet-placeholders` blocks the release until it is filled in. Classic mode has no
placeholder, since node groups use `nodeRoleArnRef`.

## 5. Reading the fleet

### 5.1 Snapshot

The snapshot loads the fleet's resources in one query whose ResourceType filter matches three API
groups (`eks.aws.upbound.io`, `ec2.aws.upbound.io`, `iam.aws.upbound.io`), joined with Unit, Space
and Target metadata and scoped by Space labels. It keys off the **group**, not a list of kinds: a Crossplane provider ships hundreds
of kinds per group and adds more each release, so a kind list would silently go stale. Unrecognized
kinds land in a generic inventory bucket rather than being dropped, and adding a group is one line.

| Resource family | ResourceType | Why it is in the snapshot |
| --- | --- | --- |
| Control plane | `eks.aws.upbound.io/v1beta2/Cluster` | version, endpoint access, logging, encryption, the Auto Mode settings, `upgradePolicy` |
| Node capacity | `…/v1beta2/NodeGroup`, `…/v1beta1/FargateProfile` | version skew against the control plane, scaling config, ForceNew fields |
| Addons | `…/v1beta1/Addon` | version, `resolveConflicts*`, `preserve` |
| Access | `…/v1beta1/{AccessEntry,AccessPolicyAssociation,PodIdentityAssociation}` | who can reach the cluster |
| Auth | `…/v1beta1/ClusterAuth` | kubeconfig provisioning for downstream Targets |
| Network | `ec2.aws.upbound.io/…` VPC, Subnet, NATGateway, RouteTable, SecurityGroup | subnet tagging, zone spread, NAT topology |
| IAM | `iam.aws.upbound.io/…` Role, RolePolicyAttachment, OpenIDConnectProvider | trust policies, attached managed policies |

The model parses both API shapes. upjet's singleton-list conversion makes `vpcConfig`,
`scalingConfig` and `accessConfig` embedded objects on `v1beta2` and one-element lists on `v1beta1`;
a fleet partway through migrating parses correctly either way, and a test asserts that the same
cluster expressed both ways yields identical entities. Malformed documents are skipped, never fatal.

Fleet scoping is `--where` plus the label shorthands (`--cluster`, `--component`, `--environment`,
`--region`, `--owner`, `--layer`, `--variant`), each compiling to `Space.Labels.<Key>` and all
AND-combined.

### 5.2 The change-impact classifier

The centerpiece, behind `plan`. For each Unit it compares the head revision with the **last released
revision** and grades every changed path through a per-Kind table derived from the `ForceNew`
markers in `terraform-provider-aws`, so the table can be checked against upstream rather than taken
on faith.

| Grade | Meaning | Example | Score |
| --- | --- | --- | --- |
| `in-place` | an ordinary update | `scalingConfig.minSize`, `labels`, `tags` | None |
| `in-place-disruptive` | in place but service-affecting | a `Cluster.version` bump (minutes long, and EKS allows one cluster update at a time); `Addon.configurationValues` under `resolveConflictsOnUpdate: OVERWRITE` | Low |
| `rolling` | in place, but EKS drains and replaces every node in the group | `NodeGroup.version`, `releaseVersion`, `launchTemplate.version` | Medium |
| `replace` | must be destroyed and recreated: **will not apply** | `NodeGroup.instanceTypes`, `amiType`, `capacityType`, `diskSize`, `subnetIds` | High |
| `replace-cluster` | the control plane must be replaced: **will not apply** | `Cluster.roleArn`, `bootstrapSelfManagedAddons`, `kubernetesNetworkConfig.serviceIpv4Cidr` | Critical |

The `replace` grade is not named after node groups because addons, subnets, IAM roles and the rest
fail the same way. Each result names the affected resource, and the remediation for a node group
points at `replace-nodegroup`.

Rule matching:

- **Version- and shape-agnostic.** The rule key drops the API version, and list indices are stripped
  from paths, so `scalingConfig.0.desiredSize` (`v1beta1`) and `scalingConfig.desiredSize`
  (`v1beta2`) hit the same rule.
- **Longest prefix wins**, so `launchTemplate.version` (`rolling`) is not shadowed by
  `launchTemplate.id` (`replace`).
- **Reference forms resolve to the field they reference.** A change to `subnetIdRefs` or
  `subnetIdSelector` is graded as a change to `subnetIds`.
- **Namespaced groups collapse onto their cluster-scoped twin.** `eks.aws.m.upbound.io` matches the
  rules for `eks.aws.upbound.io`. Without this, a namespaced cluster replacement would grade as no
  disruption, the exact failure the classifier exists to catch.
- **Never-released Units are reported, not graded.** With no baseline there is nothing to disrupt:
  creating a resource is not replacing one.

### 5.3 Findings

`findings` runs these analyzers over the snapshot, worst first:

- **`automode-invariant`**: Auto Mode's three settings, `computeConfig.enabled`,
  `kubernetesNetworkConfig.elasticLoadBalancing.enabled` and `storageConfig.blockStorage.enabled`,
  must all be present and agree. AWS rejects a partial or disagreeing set, and the managed resource
  wedges.
- **`bootstrap-addons`**: `bootstrapSelfManagedAddons` is not false on an Auto Mode cluster.
- **`support-policy`**: `version` is pinned with `upgradePolicy.supportType: STANDARD`. AWS
  auto-upgrades at the end of standard support, which then fights the pinned version and drifts
  forever.
- **`version-skew`**: a node group more than one minor behind the control plane, or ahead of it.
- **`autoscaler-conflict`**: `desiredSize` is managed while something else scales the group.
  Crossplane chose `managementPolicies` plus `spec.initProvider` over a Terraform-style
  `ignoreChanges`, with EKS node groups as its worked example, but for the object-shaped API upjet
  computes the ignore path without the list index Terraform's diff uses, so nothing is ignored and
  the provider resets the size on every reconcile
  ([provider-upjet-aws#2044](https://github.com/crossplane-contrib/provider-upjet-aws/issues/2044),
  [upjet#633](https://github.com/crossplane/upjet/pull/633)). The finding recommends Auto Mode, not
  `initProvider`, and flags `LateInitialize` in `managementPolicies` on an externally scaled
  resource as harmful.
- **`dangling-ref`**: a node group or addon whose cluster reference names a cluster other than the
  one in its Space. Under the default `resolution: Required` an unresolvable reference blocks
  reconciliation forever, visible only in the managed resource's conditions.
- **`exposure`**: a public endpoint open to `0.0.0.0/0`, control-plane logging off, no
  `encryptionConfig`, `deletionProtection: false`.
- **`inconsistent`**: clusters that share an `Environment` label diverge in control-plane version or
  addon set.

Two findings depend on reading live state and wait for `status` (§9): **`replace-refused`**, a
managed resource that is `Synced=False` with `refuse to update the external resource` (the wedge of
§2.3, after the fact), and unresolved references that only the provider can see.

### 5.4 Versions

`versions` is the fleet version matrix: each control plane, node group skew, addon versions, and the
pinned-under-`STANDARD` trap. The version arithmetic also enforces transition legality, one minor
forward and never backwards, for the write commands (§6.2). Nothing downstream checks this: the CRD
treats `version` as an ordinary optional field with no validation, the provider passes it through,
and an illegal transition becomes an `InvalidParameterException` and a permanently unsynced managed
resource.

## 6. Changing the fleet

Every write command is dry-run by default, needs `--commit --change-desc` to write, edits and
creates Units without releasing them, and never bypasses a ValidationError. Each one runs its own
edit through the classifier (§5.2) before committing and **refuses** anything that cannot be
reconciled in place, so a replacement is caught at authoring time instead of becoming a committed
but inert revision.

### 6.1 `create cluster`, `create nodegroup`, `create addon`

`create cluster` generates the full envelope, one managed resource per Unit, into a new Space: the
IAM roles and policy attachments, the VPC, subnets, gateways and route tables, the control plane,
and in classic mode node groups and addons. That is 34 Units for a three-zone Auto Mode cluster and
30 for a two-zone classic one. Knobs: `--zones` / `--zone-count`, `--vpc-cidr`,
`--nat single|per-az|none`, `--public-endpoint`, `--orphan` (`deletionPolicy: Orphan`).

- **Generation is deterministic and the zones are pinned.** A test asserts byte-identical output
  across runs.
- **Every resource's name begins with the cluster's**, node groups and addons included: the
  provider's resources are cluster-scoped, so the clusters one management cluster manages share
  one namespace of names. The Space is a base, which clusters are variants of
  ([Clusters as variants of a base](bases-and-variants.md)).
- **Safe defaults on the control plane:** `bootstrapSelfManagedAddons: false`, the complete Auto
  Mode setting trio, `upgradePolicy.supportType: EXTENDED` to pair with the pinned version,
  `deletionProtection: true`, logging of `api`, `audit` and `authenticator`, and private endpoint
  access.
- **Managed policies follow AWS's current guidance:** the node role takes
  `AmazonEC2ContainerRegistryPullOnly` rather than the older `ReadOnly`, and does not take
  `AmazonEKS_CNI_Policy`, which belongs on an IRSA or Pod Identity role. Tests assert both.

`create nodegroup` and `create addon` add to an existing cluster. They read the cluster's region,
version, `Environment` label and deletion policy back off its stored control plane, and share the
generator's code path, so a node group added later is byte-identical to one generated with the
cluster; a test asserts that too. Both warn, rather than refuse, on an Auto Mode cluster: a managed
node group alongside Auto Mode is legal but rarely intended, and Auto Mode already provides
`vpc-cni`, `coredns`, `kube-proxy` and the EBS CSI driver.

### 6.2 `upgrade cluster`, `upgrade nodegroup`, `scale nodegroup`

EKS constrains upgrade order: control plane first, then addons, then node groups, one minor at a
time. `upgrade cluster <cluster> --to <version>` produces that ordered plan and enforces two
constraints nothing downstream checks:

- **One minor forward, never backwards.**
- **Node groups already behind the current control plane are caught up first.** Advancing the control
  plane would strand them further behind than EKS supports, and node groups also move one minor at a
  time, so the command refuses and prints the catch-up commands.

It writes only the control-plane stage. Each node group stage drains and replaces every node in its
group, so it must not start until the new control plane is healthy, and that is a decision for a
person (§8). Once dev is upgraded and healthy, carrying the version to staging and every prod region
is ordinary ConfigHub promotion, which lives in `cub` rather than in this tool: **a fleet-wide
control-plane upgrade is a promotion.**

`scale nodegroup` rejects a desired size outside `[min, max]` and an inverted range, and warns when
`desiredSize` is set under `forProvider` with Update management (§5.3).

### 6.3 `fleet-edit`

One field change across every EKS resource matching a selector. It grades the path before touching
anything and refuses an immutable one outright: a fleet-wide immutable change is not a bulk edit, it
is N committed revisions that all silently do nothing. It routes to `replace-nodegroup`, one node
group at a time.

### 6.4 `replace-nodegroup`: blue/green replacement

The operation §2.3 makes necessary, and one eksctl does not have; for self-managed node groups it is
a documented manual procedure. Because ForceNew fields are identity,
`replace-nodegroup <space>/<unit> --instance-types m6i.2xlarge` is not an edit. It:

1. derives the replacement's spec from the existing node group, with the requested changes;
2. refuses when nothing immutable changes, pointing at `scale` or `upgrade` instead;
3. gives the replacement a new name (`system` → `system-v2`), since a node group's name is its AWS
   identity, and creates its Unit alongside the original;
4. stops, and prints the remaining runbook: release, wait for `Ready` and `Synced` and
   `status.atProvider.status: ACTIVE`, drain the old group, then delete its Unit.

Draining is in-cluster, imperative and out of scope (§8), so the command hands off there.

The usual way to arrive at `replace-nodegroup` is after `plan` reported a `replace`, which means the
original Unit's head already carries the edit that cannot apply. Creating the replacement does not
fix that. The command detects it, by diffing the original's head against its last released revision,
and adds a step 0: restore the original Unit to its released revision. Without it, a user would
follow the whole runbook and still have a permanently inert Unit.

The whole sequence is several revisions over several Units, with an ordering constraint (the new
group before deleting the old one) and a person in the middle. That lifecycle is the strongest
argument for keeping the EKS domain in ConfigHub rather than in a Crossplane Composition, which has
no way to express it.

## 7. Guardrails

Two mechanisms, split by what they check.

### 7.1 `guardrails install`: authoring invariants

`guardrails install` creates `vet-cel` Triggers in the shared guardrails policy Space and adds the
`eks` group to the Trigger selection of every Space holding an EKS control plane, skipping a Space
that already has its own Trigger configuration rather than overwriting it. The rules are properties
that neither the CRD nor AWS rejects until it is too late, when the managed resource is already
`Synced=False`:

| Rule | Checks |
| --- | --- |
| `eks-automode-invariant` | Auto Mode's three settings are set together |
| `eks-pinned-version-extended-support` | a pinned `version` is paired with `upgradePolicy.supportType: EXTENDED` |
| `eks-private-endpoint` | the public endpoint, if any, is not open to `0.0.0.0/0` |
| `eks-control-plane-logging` | `enabledClusterLogTypes` includes `audit` |
| `eks-secrets-encryption` | `encryptionConfig` is set |
| `eks-no-latinit` | a node group's `managementPolicies` do not include `LateInitialize` |

Rules ship advisory (`Warn=true`, so a failure attaches a ValidationWarning); promote one to
blocking with `cub trigger update <slug> --space <policy-space> --unwarn`. Whether a failure warns or
blocks is a property of the Trigger, not the rule, so the same pack can advise in dev and block in
prod. `guardrails status` shows the warnings and errors the pack has produced. The rules agree with
the `findings` analyzers by construction, through independent code paths (server-side CEL and
client-side Go).

Structural correctness, such as unknown fields, is `vet-schemas`'s job: the public CRD catalog it
reads covers the `eks`, `ec2` and `iam` upbound groups.

### 7.2 The classifier, enforced server-side

ConfigHub declares the classifier's grades (§5.2) for the provider's `eks`, `ec2` and `iam` types as
built-in resource-type specs, as of v0.11.34: four attributes, one per grade that carries a score,
`disruption-critical`, `disruption-high`, `disruption-medium` and `disruption-low`. It declares them
for every version, in the shape of each (the list-shaped `v1beta1` included), in both the
cluster-scoped and the namespaced groups, and on each reference's `*Ref`, `*Refs` and `*Selector`
as well as on the field they set. So a `vet-disruption` Trigger grades every change against the
Unit's last released revision with nothing to register first:

```bash
cub trigger create --space <space> --warn eks-disruption Mutation Kubernetes/YAML \
  -- vet-disruption --score-threshold=High
```

A test holds the classifier's table to ConfigHub's declarations, rule for rule in both directions,
so the client-side report and the server-side check cannot disagree; a ConfigHub release that
changed a declaration would fail it when the SDK is updated. The `metadata.name` rules are the
classifier's alone: renaming a managed resource makes a new one, which `vet-disruption` sees as one
resource removed and another added. Three settings are independent, so one Trigger definition serves
every environment:

| Environment | `--score-threshold` | `--warn` | Effect |
| --- | --- | --- | --- |
| dev | `Critical` | yes | nothing blocks; a cluster replacement warns |
| staging | `High` | no | cluster and node group replacements block; rolling changes pass |
| prod | `Medium` | no | rolling changes block too: a node roll is a scheduled event |

Give the Trigger a description that names the way out: "this change replaces the node group; use
`cub eks-cp replace-nodegroup`."

## 8. Safety model

Read commands only read. Write commands are dry-run by default, show what they would change, require
`--change-desc`, and never bypass a ValidationError. The tool **edits and creates Units; it does not
release them**: rolling out is a separate, deliberate `cub release publish`. Specific to
infrastructure, roughly in order of severity:

- **`replace-cluster` changes are refused** by every write command, and `plan` reports them as
  blocking. There is no accidental control-plane replacement.
- **`replace` changes are refused in place** and routed to blue/green (§6.4), because in place they
  are not risky but inert (§2.3), which is worse.
- **Draining is out of scope, and the tool says so.** eksctl's drain is a converging imperative loop
  over live pod state: the Eviction API, PodDisruptionBudget handling, a DaemonSet ignore list,
  re-looping to catch concurrent scale-ups. It cannot be expressed as desired state, and pretending
  otherwise would be the most dangerous thing this tool could do. `replace-nodegroup` and
  `upgrade cluster` stop at the drain boundary and hand off.
- **`forceUpdateVersion: true` evicts past PodDisruptionBudgets.** Never a default.
- **Deletion is guarded at two layers.** Crossplane's `deletionPolicy` (or leaving `Delete` out of
  `managementPolicies`) decides what happens to the AWS resource when the managed resource goes
  away; the generated control plane also sets AWS's own `deletionProtection: true`. Deleting the
  Unit of a cluster with `deletionPolicy: Delete` deletes the cluster.
- **`Addon` `resolveConflictsOnUpdate: OVERWRITE`** is the coherent choice when ConfigHub is the
  source of record, but it discards changes made outside ConfigHub, and the tool says so when it
  generates one.
- **VPC teardown fails** while load balancers created by in-cluster controllers still exist. eksctl
  cleans those up imperatively by walking Services, Ingresses and Gateways; a declarative tool cannot
  inherit that, so the tool reports it rather than pretending.

## 9. Roadmap

Built: `snapshot`, `list`, `get`, `versions`, `plan`, `findings`, `create cluster|nodegroup|addon`,
`set-cluster`, `scale nodegroup`, `upgrade cluster|nodegroup`, `replace-nodegroup`, `fleet-edit`,
`guardrails install|status`.

Next:

- **Clusters as variants of a base**: the rest of [the design](bases-and-variants.md), which
  `set-cluster` starts: write commands that choose base or variant, upgrade ordering that holds
  across a promotion, `plan` grading promotions, and `delete cluster`.

- **`status <cluster> [--live]`**: intent versus reality, from the managed resources' conditions and
  `status.atProvider`, read back through ConfigHub's live state. It brings the `replace-refused`
  finding (§5.3), the one problem no other layer surfaces. Resolved-reference fields (§4.3) are
  expected divergence there, not drift: a `*Ref`, `*Refs` or `*Selector` field explains the field it
  resolves, by a naming convention uniform across upjet providers.
- **`consistency`**: the cross-region and cross-environment report as its own command, grouping a
  component's clusters by `Environment` and `Region`.
- **Reference integrity across every kind**: extend `dangling-ref` from cluster references to every
  `*Ref` without a matching Unit and every `*Selector` that matches nothing.
- **Reference Links**: ConfigHub knows the `*Ref` and `*Refs` fields as references to the types they
  name, as of v0.11.34. Create the Links between the Units the tool generates (NodeGroup → Cluster,
  Cluster → Role, Addon → Cluster, AccessPolicyAssociation → AccessEntry, Subnet → VPC, …), so that
  each reference is checked against the Unit it names.
- **Destroy gate**: set a ConfigHub destroy gate alongside `deletionPolicy` on every prod cluster the
  tool generates.
- **Profiles**: reusable edits (`cluster-private`, `automode-default`, `addons-baseline`,
  `nodegroup-spot`, `logging-full`) stored as Invocations, as cub-manage does.
- **`import`**: adopt existing clusters as observe-only managed resources, with
  `managementPolicies: [Observe]` and the `crossplane.io/external-name` annotation. This is the
  honest answer to "we already have 40 clusters."
- **Agent skills**: `eks-audit`, `eks-plan`, `eks-findings`, `eks-lifecycle`, `eks-fleet` and
  `eks-guardrails`, routing to the general ConfigHub skills for mutation, release and rollback.

Deferred, each for a reason:

- **Namespaced `.m.upbound.io` resources** for generation. The classifier already handles them.
- **Backlog findings**: cost posture (instance families, NAT per zone versus one), IRSA to Pod
  Identity migration, subnet tagging for load balancer placement, Hybrid Nodes and Outposts.

## 10. The infrastructure family

Most of what `cub-eks-cp` builds is not specific to EKS:

- The **change-impact classifier** applies to every upjet provider, all of which have ForceNew fields
  with the same silent wedge. The table is per resource; the machinery is not.
- **Reference registration** is mechanical across upjet providers, since `*Ref`/`*Refs`/`*Selector`
  is a uniform convention.
- The **snapshot, findings, fleet edit and guardrails** structure is shared with cub-manage.

So natural siblings are GKE and AKS (same shape, different provider) and RDS or VPC (same provider,
different service). More interesting is the chain with cub-manage: `cub-eks-cp` provisions the
cluster, and cub-manage governs the namespaces, RBAC, network policy and workloads inside it. One
continuous config-as-data chain from VPC to container security context.

## 11. References

Crossplane and the AWS provider:

- [crossplane-contrib/provider-upjet-aws](https://github.com/crossplane-contrib/provider-upjet-aws):
  `config/cluster/eks/config.go` (reference extractors, late-initialization ignores),
  `package/crds/eks.aws.upbound.io_*.yaml`
- [crossplane/upjet](https://github.com/crossplane/upjet): `pkg/controller/external_tfpluginsdk.go`
  (`assertNoForceNew`)
- [upjet#78](https://github.com/crossplane/upjet/issues/78): Crossplane never deletes a resource
  because of a `forProvider` change (§2.3)
- [one-pager-ignore-changes.md](https://github.com/crossplane/crossplane/blob/main/design/one-pager-ignore-changes.md):
  why there is no `ignoreChanges`; `managementPolicies` and `initProvider` instead
- [provider-upjet-aws#2044](https://github.com/crossplane-contrib/provider-upjet-aws/issues/2044),
  [upjet#633](https://github.com/crossplane/upjet/pull/633): the `desiredSize` ignore-path bug (§5.3)
- [provider-upjet-aws#1749](https://github.com/crossplane-contrib/provider-upjet-aws/issues/1749):
  `computeConfig.nodeRoleArn` has no reference field (§4.6)
- `crossplane-runtime` `pkg/reconciler/managed/api.go`: the reference resolver's server-side apply
  field manager, since v1.15.0 ([crossplane-runtime#623](https://github.com/crossplane/crossplane-runtime/pull/623))

Argo CD:

- [Crossplane with Argo CD](https://docs.crossplane.io/latest/guides/crossplane-with-argo-cd/):
  annotation-based tracking, health checks, `ProviderConfigUsage` exclusion
- [`resource_customizations/_.upbound.io/_/health.lua`](https://github.com/argoproj/argo-cd/blob/master/resource_customizations/_.upbound.io/_/health.lua):
  the built-in managed-resource health check
- [argo-cd#25110](https://github.com/argoproj/argo-cd/issues/25110),
  [#20178](https://github.com/argoproj/argo-cd/issues/20178),
  [#9071](https://github.com/argoproj/argo-cd/issues/9071): limits of `managedFieldsManagers` (§4.3)
- [Diff strategies](https://argo-cd.readthedocs.io/en/stable/user-guide/diff-strategies/):
  client-side three-way versus server-side diff

AWS and eksctl:

- [EKS Auto Mode](https://docs.aws.amazon.com/eks/latest/userguide/automode.html),
  [node IAM role](https://docs.aws.amazon.com/eks/latest/userguide/create-node-role.html)
- [eksctl](https://github.com/eksctl-io/eksctl): the `ClusterConfig` schema and command behavior
  (§2, §8)
- `terraform-provider-aws`: the `ForceNew` markers on `aws_eks_cluster`, `aws_eks_node_group` and
  `aws_eks_addon` that the classifier's table is derived from (§5.2)

Schemas:

- [datreeio/CRDs-catalog](https://github.com/datreeio/CRDs-catalog): the CRD schemas `vet-schemas`
  reads, including the `eks`, `ec2` and `iam` upbound groups
