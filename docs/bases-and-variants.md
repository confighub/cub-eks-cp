# Clusters as variants of a base

Status: proposed. Section 3, and what §4 marks built, are built; the rest is design.

## 1. The problem

`create cluster` writes one Space per cluster, with every resource named after the cluster. That
works for one cluster. A fleet of clusters of the same shape wants what ConfigHub gives
applications: one base, a variant per cluster, and a change made once in the base and promoted
to the variants, with each variant's own values kept.

ConfigHub already has the pieces:

- `cub variant create <variant> <base> --target <management-cluster>/target` clones a Space,
  links each clone to its base Unit, sets the variant's release Target, and creates the Argo CD
  Application that deploys it. A Space `create cluster` writes has no Target, so it is not
  deployed until something sets one; making the cluster a variant is that something.
- `cub variant promote` merges the base's changes into a variant. A rename in the variant is
  detected, so a promotion after one keeps the variant's names and brings in the base's other
  changes.
- Guards: a value written with `Override=Upstream` is not overwritten by a promotion, which needs
  clearance for that guard to do so.

What is missing is the step between: a clone of the base describes the base's cluster. Every
resource's name, every `*Ref`, every label and selector, the AWS `Name` tags, the region and the
availability zones are the base's.

## 2. The model

- **The base** is the Space `create cluster` writes, the base of a Component, as an installed
  package's Space is: Component `eks-<name>` and Space `<component>-base` unless `--component`
  and `--space` name others. It is labeled `Variant=base`, and has no Target, so it deploys
  nowhere. Its cluster name is a placeholder for the variants' names; a name such as the
  application's (`apptique`) reads well.
- **A cluster is a variant.** Its Space is released to the Crossplane management cluster, and
  its Space labels `Cluster` and `Region` say which cluster it is.
- **What a variant changes**, and so guards with `Override=Upstream`:
  - Identity: the cluster's name, and with it every name derived from it, and the region and
    zones. These are set once, before the variant is first released, by `set-cluster` (§3).
  - Per-environment settings: endpoint access, node pool sizes, deletion policy, `Environment`
    tags. These are ordinary edits in the variant, made with the write commands, which guard
    them when the target Space is a variant (§4.4).
- **What the base changes**, and promotion carries: the shape. Kubernetes version, addons and
  their versions, node groups, the VPC layout, IAM policies.

The read commands already leave bases out: a Unit in a Space with no Target is canonical, and
the snapshot excludes canonical Units from the fleet, so one cluster is not counted twice.

## 3. `set-cluster` (built)

```bash
cub-eks-cp create cluster apptique --region us-east-1 --commit --change-desc "apptique clusters"
cub variant create prod-us-1 eks-apptique-base --target mgmt/target --prune
cub-eks-cp set-cluster eks-apptique-prod-us-1 --name prod-us-1 --region us-east-1 \
  --commit --change-desc "Cluster prod-us-1"
cub release publish eks-apptique-prod-us-1
```

`set-cluster <space> --name <name> [--region <region>] [--auto-node-role-arn <arn>]` reads the
Space's current cluster name and region from its EKS Cluster resource, then, in one revision per
Unit:

- runs ConfigHub's `set-name-prefix` function, which renames every resource whose name is the old
  cluster name or starts with it followed by `-` or `.`, and every reference to such a resource
  (every path the Kubernetes toolchain knows as a reference, which includes the Crossplane AWS
  providers' `*Ref` fields);
- runs `set-yq` for what is not a name or a reference: the `cluster` labels and the selectors that
  match them, the `Cluster` and `Name` tags, Auto Mode's `computeConfig.nodeRoleArn` (whose role
  name embeds the cluster's), and, with `--region`, every resource's region and availability zone.

In a variant (a Space whose Units have upstreams), it renames from the base's cluster name and
region, read from the base Space's `Cluster` and `Region` labels, as well as from the variant's
own, and the edits are guarded with `Override=Upstream`, so promotions keep them. It then sets the Space's `Cluster` and `Region`
labels and the Units' `cluster` label. It is a dry run unless given `--commit`.

A cluster's name and region are its identity in AWS: changing them on a cluster that exists
replaces it. So `set-cluster` refuses a Space any of whose Units has been released.

Both the function and the `set-yq` edits leave a value that already has the new name alone, so a
second run changes nothing, even when the new name begins with the old one (`apptique` to
`apptique-prod`).

The function is general: a variant of anything named after its base wants it, not only clusters.
`set-cluster` is the porcelain that knows which other fields carry an EKS cluster's identity.

## 4. Changes to the other commands

### 4.1 `create cluster` writes a base

Built: the Space is the base of a Component, which is created when it does not exist, and is
labeled `Variant=base`; the command prints the variant steps rather than `cub release publish`.
With the Component, `cub variant create` names each variant's Space `<component>-<variant>`
without a `--space-pattern`.

Proposed: split the flags by where the value belongs. Shape (`--version`, `--auto-mode`,
`--node-pools`, `--nat`, `--vpc-cidr`, addons, node groups) stays on `create cluster`. Identity
(`--region`, `--zones`) moves to `set-cluster`, leaving the base's region a default.
Per-environment settings (`--environment`, `--public-endpoint`, `--orphan`) become variant edits,
or stay on `create cluster` for the single-cluster case. `create cluster --variant <name>` could
do the whole sequence for one cluster.

### 4.2 Names that carry the cluster

Built: node groups and addons are named after their cluster too (`prod-us-1-system`, not
`system`). The provider's resources are cluster-scoped, so the clusters one management cluster
manages share one namespace of names, and two clusters' node groups named `system` would be one
resource. The Units' slugs keep the short names.

### 4.3 Reading by cluster

Built: `get` and `create addon|nodegroup` find a base by its cluster name when no deployed cluster
has it, so a resource can be added to the base and promoted to every variant.

Proposed: the read commands key a cluster by its Space's `Cluster` label as well as the Cluster
resource's name, so a variant whose `set-cluster` has not run yet is reported as such rather
than as a second cluster with the base's name. `snapshot` lists bases separately, with the
variants made from each.

### 4.4 Write commands choose base or variant

`upgrade cluster|nodegroup`, `scale nodegroup` and `fleet-edit` take a Space or a Unit. Given a
base, the change is made there and reaches clusters by promotion. Given a variant, it is guarded
with `Override=Upstream` so that the next promotion keeps it; `--no-guard` leaves it to be
overwritten. Each prints which it did.

### 4.5 Upgrade ordering across a promotion

`upgrade cluster` enforces EKS's order: the control plane first, one minor version at a time,
then node groups and addons. A promotion does not go through it: a base raised from 1.33 to 1.35
and promoted asks a variant's control plane to skip a version, and its node groups to move with
it in one release.

Proposed: install the ordering as validating Triggers with `guardrails install`, so that it holds
whichever way the change arrives: a control-plane version more than one minor ahead of the
version the cluster runs, and a node group's version ahead of its control plane's, are
ValidationErrors. The first needs the version the cluster runs, which is in `status.atProvider`
and so in the cluster's live state rather than its configuration; until a Trigger can read live
state, `plan` reports it.

### 4.6 `plan` grades promotions

`plan` grades pending changes as in-place, rolling or replacement. A promotion preview
(`cub variant promote --dry-run`) is a pending change too, and the one most likely to touch many
clusters at once. `plan --promote <variant>` grades it before it is made.

### 4.7 Units added to the base after the rename

A Unit added to the base after a variant was renamed is cloned into the variant by the next
promotion with the base's names, because the rename applied to the Units the variant had. ConfigHub
handles the same problem for namespaces: a Space's `Namespace` label is applied to every Unit
cloned into it. Proposed for ConfigHub: a `NamePrefix` Space label, applied with `set-name-prefix`
the same way, and set by `set-cluster`. Until then, re-run `set-cluster` after a promotion that
adds Units: it renames them from the base's name and region, and changes nothing else.

### 4.8 `delete cluster`

Deleting a cluster takes several steps, in order:

1. Release `deletionProtection: false`, and confirm it took effect in `status.atProvider`.
2. Let the Application prune: `cub variant create --prune` sets it, otherwise turn it on.
3. Empty the Units, and publish them. Crossplane deletes the AWS resources; the cluster takes
   about 8 minutes.
4. Delete the CloudWatch log group `/aws/eks/<cluster>/cluster`, which EKS creates and nothing
   deletes. Generating it as a Crossplane CloudWatch Logs `Group` resource would make it part of
   the cluster, and needs that provider on the management cluster.
5. Delete the Space. Units with a `Released` delete gate are published empty first.

`delete cluster <space>` would do these, dry run by default.

### 4.9 Smaller changes

- **Zones from AWS.** The default zones are the region's first three letters (`a`, `b`, `c`),
  which not every account has in every region. `set-cluster` and `create cluster` can read them
  with `aws ec2 describe-availability-zones` when the AWS CLI is there.
- **The node role ARN.** Auto Mode's `computeConfig.nodeRoleArn` has no reference field, so it is
  written literally. `set-cluster` keeps the base's account and renames the role; reading the
  account from `aws sts get-caller-identity` would let `create cluster` fill it with no flag.
- **`--public-access-cidrs`** to go with `--public-endpoint`, which today opens the endpoint to
  `0.0.0.0/0`.
- **Namespaced `.m.` APIs.** With the namespaced Crossplane resources, a variant's namespace
  separates clusters, so names need not carry the cluster at all and `set-name-prefix` is needed
  only for the AWS names. This waits on the generator's support for them (design §9).

## 5. Risks

- **`--prune` deletes AWS resources.** A Unit removed from a variant, or from the base and
  promoted, deletes its resource. That is what `delete cluster` relies on and what a mistaken
  promotion would do too. The cluster's `deletionProtection` guards the cluster itself, and
  `--orphan` leaves resources in place; guardrails could refuse a promotion that removes a Unit
  from a released variant.
- **A rename of a released variant replaces the cluster.** `set-cluster` refuses it. Other edits
  to names, with `set-name-prefix` directly or by hand, are not checked.
