# cub-eks-cp — EKS cluster manager for ConfigHub

`cub-eks-cp` manages **AWS EKS clusters as data**: the control plane, node capacity,
addons, access entries, and the VPC and IAM resources a cluster needs — stored as
ConfigHub Units containing **Crossplane managed resources**, across a whole fleet
of cluster-Spaces. It is designed for use by an AI agent in a terminal, and follows
the conventions of [cub-manage](https://github.com/confighub/cub-manage), which manages the Kubernetes
configuration that runs on such clusters.

**Why not just eksctl?** The command shape here is deliberately eksctl's — `create
cluster`, `upgrade cluster`, `scale nodegroup`. The substrate is not. eksctl is a
generator plus an imperative executor: its config file is an input to a one-shot
run, and the real state lives in CloudFormation stacks. A Crossplane managed
resource *is* the desired state, continuously reconciled. ConfigHub adds what
neither has — a versioned, fleet-queryable, promotable, gated record. Two things
fall out of that for free: **a control-plane upgrade becomes a promotion**
(dev → staging → every prod region, override-preserving), and **a nodegroup scale
becomes a Unit mutation** with a diff and a revision.

**Why a manager, not just `cub unit update`?** Because of one sharp edge.
Terraform destroys and recreates a resource when an immutable field changes.
Crossplane *refuses*: it returns `refuse to update the external resource because
the following update requires replacing it`, and retries forever. So editing
`instanceTypes` on a nodegroup leaves you with a committed revision, a clean
diff, a successful apply — and **nothing happening, permanently**. Every signal
reads as success while the record and reality silently diverge. `cub-eks-cp plan`
grades each pending change as in-place, rolling, or a replacement, so that is
caught at the source of record instead of in a controller log nobody is reading.
For a Crossplane managed resource, immutable fields are *identity*, not
configuration — so changing one is handled as a blue/green replacement, which
eksctl has no command for at all.

The design, and the reasoning behind each command, is in [docs/design.md](docs/design.md).

## Install

```sh
cub plugin install confighub/cub-eks-cp            # the latest release
cub plugin install confighub/cub-eks-cp@v0.1.0     # a given release
cub plugin upgrade eks-cp                          # move to the latest release
```

Installed as a plugin it runs as `cub eks-cp ...`; the binary also runs standalone
as `cub-eks-cp ...`, with identical behavior. It uses your `cub` session. Sign in
with `cub auth login`, then check with:

```sh
cub eks-cp preflight
```

## Commands

| Command | Kind | What it does |
|---|---|---|
| `preflight` / `version` | diag | Verify the ConfigHub session; print version |
| `snapshot` | read | Per-cluster inventory of EKS, EC2, and IAM resources |
| `list` | read | Enumerate managed resources across the fleet |
| `get` | read | The assembled view of one cluster |
| `versions` | read | Fleet version matrix: control planes, node-group skew, addon versions |
| `plan` | read | Grade pending changes: in-place / rolling / replacement |
| `findings` | read | Severity-ranked findings across all analyzers |
| `create cluster` | write | Generate the full envelope of Units for a new cluster, as a base |
| `set-cluster` | write | Give a variant of a base its own cluster name and region |
| `upgrade cluster` | write | Staged control-plane upgrade with EKS ordering enforced |
| `upgrade nodegroup` | write | Roll a node group to a new version |
| `scale nodegroup` | write | Set min / max / desired size |
| `create nodegroup` / `create addon` | write | Add a node group or addon to an existing cluster |
| `replace-nodegroup` | write | Blue/green replacement for immutable-field changes |
| `fleet-edit` | write | One field change across every EKS resource matching a selector |
| `guardrails install` / `status` | write | Validating-Trigger pack; show gates and warnings |

Not yet built: `status` (intent vs reality, from managed-resource conditions),
`consistency` (cross-region drift), and `import` (adopting existing clusters).
See the [design](docs/design.md#9-roadmap).

Read commands default to JSON (`-o json`); pass `-o table` for a human view.
Write commands are **dry-run by default** and require `--commit --change-desc`;
they create and edit Units but never publish them (that is a separate
`cub release publish <space>`), and never bypass ValidationErrors.

## Scoping the fleet

Read commands take one flat ConfigHub Unit filter plus label shorthands, all
`AND`-combined:

| Flag | Compiles to |
|---|---|
| `--where` | used verbatim |
| `--cluster` | `Space.Labels.Cluster = '<value>'` |
| `--component` | `Space.Labels.Component = '<value>'` |
| `--environment` | `Space.Labels.Environment = '<value>'` |
| `--region` | `Space.Labels.Region = '<value>'` |
| `--owner` / `--layer` / `--variant` | `Space.Labels.Owner` / `.Layer` / `.Variant` |

ConfigHub `where` is flat **`AND`-only — no parentheses, no `OR`**. Note that
`--cluster` is server-side here, unlike in cub-manage, where it filters
on the Target slug client-side: for `cub-eks-cp` **a cluster is a Space**, because
its Units *describe* a cluster rather than deploy to one.

## Model

A cluster is a **Space**, labelled `Cluster`, `Region`, `Environment`,
`Provider=aws`: a variant of the base `create cluster` writes, in a Component. Inside it, **one managed resource per Unit** — so
a nodegroup scale never shares a revision, a diff, or a ValidationError with the
control plane.

The Space's Target is the **Crossplane management cluster**: ConfigHub publishes
the Units, ArgoCD syncs them there, and Crossplane reconciles them into AWS. The
resulting EKS cluster then becomes a Target for application Spaces — so the
fleet's own topology is config-as-data too.

Resources are addressed by ConfigHub ResourceType, which is `group/version/Kind`
— e.g. `eks.aws.upbound.io/v1beta2/Cluster`. Targeting is
[`crossplane-contrib/provider-upjet-aws`](https://github.com/crossplane-contrib/provider-upjet-aws)
v2.6.x, on the object-shaped `v1beta2` API (not the deprecated list-shaped
`v1beta1`). **EKS Auto Mode is the default** for node capacity — it removes the
`NodeGroup` resource entirely, and with it a class of autoscaler conflicts that
is currently unfixable upstream.

## Grading a pending change

`plan` is the command this tool exists for.

```bash
cub-eks-cp plan -o table
cub-eks-cp plan --blocking-only        # only what cannot be applied at all
```

Terraform destroys and recreates a resource when an immutable field changes.
**Crossplane refuses** — it returns `refuse to update the external resource
because the following update requires replacing it`, the managed resource goes
`Synced=False`, and it retries forever while AWS is never touched. So bumping a
node group's `instanceTypes` gives you a committed revision, a clean diff, and a
successful apply — and then nothing happens, permanently. Every signal reads as
success while the record and reality silently diverge.

`plan` compares each Unit's head revision against its **last-applied** revision
and grades every changed field:

| Grade | Meaning |
|---|---|
| `in-place` | an ordinary update |
| `in-place-disruptive` | in place, but service-affecting (control-plane upgrade, addon restart) |
| `rolling` | in place, but EKS drains and replaces every node in the group |
| `replace` | the resource must be destroyed and recreated — **will not apply** |
| `replace-cluster` | the EKS control plane must be replaced — **will not apply** |

Units that have never been applied are reported and not graded: with no baseline
there is nothing to disrupt, because creating a resource is not replacing one.

## Upgrading and scaling

Every write command grades its own change through the same classifier `plan`
uses, and **refuses** anything that cannot be reconciled in place — so a
node-group replacement is caught before it becomes a committed-but-inert
revision, not after.

```bash
cub-eks-cp scale nodegroup <space>/<unit> --nodes-min 3 --nodes-max 12
cub-eks-cp upgrade nodegroup <space>/<unit> --to 1.35
cub-eks-cp upgrade cluster <cluster> --to 1.35
```

`upgrade cluster` produces the **ordered** plan EKS requires, and enforces two
constraints nothing downstream checks:

- **One minor at a time, never backwards.** The CRD marks `version` as an
  ordinary optional field with no validation and the provider passes it through,
  so an illegal transition becomes an `InvalidParameterException` and a
  permanently unsynced managed resource rather than an error you would see.
- **Node groups already behind the current control plane are caught up first.**
  Advancing the control plane would strand them further behind than EKS
  supports, and node groups also move one minor at a time — so the command
  refuses, and prints the catch-up commands to run first.

It writes only the control-plane stage; the node-group stages each drain and
replace every node in their group, so they are yours to run once the control
plane is healthy.

## Replacing a node group

When `plan` reports a change as `replace`, this is the way out:

```bash
cub-eks-cp replace-nodegroup <space>/<unit> --instance-types m6i.2xlarge
```

A node group's name is its identity in AWS, so the replacement gets a new one
(`system` → `system-v2`) and both coexist for a controlled swap. The command
creates the replacement Unit and stops — it does not apply anything, drain
anything, or delete anything, and it prints the remaining steps for you to run.
Draining is a converging imperative loop over live pod state, and is out of scope
by design.

It refuses when nothing immutable actually changes, pointing you at `scale` or
`upgrade` instead. And if the original Unit already carries a committed
immutable edit — the usual reason you are here — it says so, because creating
the replacement does not un-wedge the original.

eksctl has no command for this; for self-managed node groups it is a documented
manual procedure.

## Fleet operations and guardrails

```bash
cub-eks-cp fleet-edit --kind Cluster --path spec.forProvider.upgradePolicy.supportType --value EXTENDED
cub-eks-cp guardrails install
cub-eks-cp guardrails status
```

`fleet-edit` grades the path before touching anything and **refuses** an
immutable one outright — a fleet-wide immutable change is not a bulk edit, it is
a bulk silent failure. Carrying a version bump on from a base Space to the
Spaces cloned from it is variant promotion, which lives in `cub` and the
**promote-release** skill rather than in this tool.

`guardrails install` creates validating Triggers in a policy Space and wires them
to every cluster Space, skipping any Space that already has its own Trigger
configuration rather than clobbering it. Rules ship **advisory** (`Warn=true`,
so failures attach a ValidationWarning); promote one to blocking with `cub trigger
update <slug> --space common --unwarn`. Gate-versus-warning lives on the
Trigger, not the rule, so the same pack can advise in dev and block in prod.

To have ConfigHub enforce `plan`'s grading on every change as well, attach a
`vet-disruption` Trigger. ConfigHub v0.11.34 and later declare the same grades
for the provider's types, so there is nothing to register first:

```bash
cub trigger create --space <space> --warn eks-disruption Mutation Kubernetes/YAML \
  -- vet-disruption --score-threshold=High
```

A test holds `plan`'s table to ConfigHub's declarations, so the client-side
report and the server-side check cannot disagree. `--score-threshold` picks which
severities fail; `--warn` decides whether a failure warns or blocks.

## Creating a cluster

```bash
# Dry run: see the 34 Units that would be generated.
cub-eks-cp create cluster prod-use1 --region us-east-1 --version 1.34 --environment prod -o table

# Write them into Space eks-prod-use1-base, the base of Component eks-prod-use1.
cub-eks-cp create cluster prod-use1 --region us-east-1 --version 1.34 --environment prod \
  --commit --change-desc "Create prod-use1 EKS cluster"

cub-eks-cp get prod-use1 -o table
```

Auto Mode is the default; `--auto-mode=false` generates classic managed node
groups plus the baseline addons instead. Other knobs: `--zones` / `--zone-count`,
`--vpc-cidr`, `--nat single|per-az|none`, `--public-endpoint`, `--orphan`.

Two things worth knowing about the output:

- **Availability zones are pinned into the Units.** eksctl randomizes AZ
  selection per invocation, so the same config yields different infrastructure.
  Here the same input always produces the same output.
- **Auto Mode's `computeConfig.nodeRoleArn` is written as `confighubplaceholder`.**
  It is the one value that cannot be a reference — the provider gives it no
  Ref/Selector — so it must be supplied once the node Role exists, or up front
  via `--auto-node-role-arn`. `vet-placeholders` blocks apply until it is filled,
  which is the intended behavior rather than a gap. Classic mode has no
  placeholder, since node groups use `nodeRoleArnRef`.

Adding to an existing cluster later uses the same generator, so a node group
created now is byte-identical to one the cluster was created with:

```bash
cub-eks-cp create nodegroup prod-use1 batch --capacity-type SPOT --nodes-min 0 --nodes-max 20
cub-eks-cp create addon prod-use1 aws-efs-csi-driver
```

Both read the cluster's region, version, environment, and deletion policy from
its existing control plane, so the new resource matches. Both warn rather than
block when the cluster runs Auto Mode — a managed node group alongside Auto Mode
is legal but rarely intended, and Auto Mode already provides `vpc-cni`,
`coredns`, `kube-proxy`, and the EBS CSI driver.

Nothing is published. Rolling out is a separate `cub release publish <space>`.

### Clusters as variants of a base

The Space `create cluster` writes is the base of a Component, as an installed
package's is: Component `eks-<name>` (or `--component`), Space
`<component>-base` (or `--space`), labeled `Variant=base`, with no Target, so it
deploys nowhere. Each cluster is a variant of it, released to the Crossplane
management cluster, and `set-cluster` gives the variant its own cluster.
`cub variant create` names the variant's Space `<component>-<variant>`:

```bash
cub-eks-cp create cluster apptique --region us-east-1 \
  --commit --change-desc "Base for the apptique clusters"
cub variant create prod-use1 eks-apptique-base --target mgmt/target --prune
cub-eks-cp set-cluster eks-apptique-prod-use1 --name prod-use1 --region us-east-1 \
  --commit --change-desc "Cluster prod-use1"
cub release publish eks-apptique-prod-use1
```

`set-cluster` renames every resource, and every reference, label, selector and
`Name` tag that carries the base's cluster name, with ConfigHub's
`set-name-prefix` function, and moves every resource and availability zone to
`--region`. Its edits are guarded with `Override=Upstream`, so a change made in
the base and promoted with `cub variant promote` keeps each cluster's name and
region. It refuses a Space that has been released, since renaming a cluster
that exists replaces it. After a promotion that adds Units to the variant, run
it again to rename them. `create nodegroup` and `create addon` accept the base's
cluster name, to add a resource to every cluster made from it. The design is in
[Clusters as variants of a base](docs/bases-and-variants.md).

### Deploying to the new cluster

The cluster's Space describes the cluster's AWS resources. Its Target is the
Crossplane management cluster that applies them, not the new cluster. To deploy
applications to the new cluster, attach it to ConfigHub once it is `ACTIVE`:

```bash
cub cluster attach prod-use1 --provider eks --aws-region us-east-1 --grant-access
```

`--provider eks` reads the cluster's credentials through `aws eks
update-kubeconfig`, with the usual AWS profile and environment. The cluster
grants its bootstrap admin access to the identity that created it, which here is
the Crossplane provider's, so your own AWS identity is refused until it has an
access entry. `--grant-access` adds one, with the `AmazonEKSClusterAdminPolicy`;
without it, attach prints the commands that would. Attach then installs Argo CD,
and creates the cluster's Space with its OCI Target, which application Spaces
release to. `cub cluster detach` undoes it, and leaves the cluster running.

## Build

```bash
make build      # -> bin/cub-eks-cp
make test
```

Install a build as the plugin, or run `bin/cub-eks-cp` directly:

```bash
cub plugin install ./bin/cub-eks-cp
```

## Release

Push a tag `vX.Y.Z` on `main`. The release workflow tests, builds a binary for
Linux and macOS on amd64 and arm64 with the version stamped in, and publishes
them as a GitHub release, which is what `cub plugin install confighub/cub-eks-cp`
installs.

```bash
git tag v0.1.0 && git push origin v0.1.0
```
