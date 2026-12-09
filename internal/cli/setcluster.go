// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/confighub/sdk/cliutil"
	"github.com/confighub/sdk/core/cubapi"
	api "github.com/confighub/sdk/core/function/api"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"github.com/confighub/sdk/managerkit"
	"github.com/confighub/sdk/managerkit/write"

	"github.com/confighub/cub-eks-cp/internal/cub"
	"github.com/confighub/cub-eks-cp/internal/eks"
	"github.com/confighub/cub-eks-cp/internal/snapshot"
)

// A cluster's name becomes the EKS cluster's name and the prefix of its IAM role names, which
// IAM limits to 64 characters; "-cluster-role" is the longest suffix the generator adds.
var (
	clusterNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,49}$`)
	regionPattern      = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
)

// variantGuard records a value as set on purpose over the upstream's, so a promotion from the
// base does not overwrite it.
var variantGuard = goclientnew.GuardStamp{api.GuardKeyOverride: api.GuardOverrideUpstream}

type setClusterReport struct {
	Command   string           `json:"command"`
	Space     string           `json:"space"`
	OldName   string           `json:"oldName"`
	Name      string           `json:"name"`
	OldRegion string           `json:"oldRegion"`
	Region    string           `json:"region"`
	Guarded   bool             `json:"guarded"`
	DryRun    bool             `json:"dryRun"`
	Mutated   int              `json:"mutated"`
	Diffs     []write.UnitDiff `json:"diffs,omitempty"`
}

func newSetClusterCmd() *cobra.Command {
	var (
		commit      cliutil.CommitFlags
		output      string
		name        string
		region      string
		nodeRoleARN string
	)
	cmd := &cobra.Command{
		Use:   "set-cluster <space>",
		Short: "Give a cluster Space the name and region of the cluster it is to create",
		Long: fmt.Sprintf(`Give a cluster Space the name and region of the cluster it is to create.

The Space 'create cluster' writes is a base: deploy a cluster from it as a variant,
one per cluster, and give each variant its own cluster with this command:

  cub variant create prod-us-1 eks-apptique --target mgmt/target --prune \
    --space-pattern 'template:eks-{{.Labels.Variant}}'
  %s set-cluster eks-prod-us-1 --name prod-us-1 --region us-east-1 --commit --change-desc "…"
  cub release publish eks-prod-us-1

The base's resources are named after its cluster, and refer to each other by those
names. This renames every resource, and every reference, label, selector and Name
tag that carries the base's cluster name, with the set-name-prefix function and
set-yq. With --region it also moves every resource and availability zone to the
region. In a variant, the values it writes are guarded with Override=Upstream, so a
promotion from the base does not overwrite them. The Space's Cluster and Region
labels are set too.

A cluster's name and region are its identity in AWS: changing them on a cluster
that exists replaces it. So the command refuses a Space any of whose Units has
been released.`, InvocationName()),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			changeDesc, dryRun, err := commit.Validate(fmt.Sprintf("set-cluster %s --name %s", args[0], name))
			if err != nil {
				return err
			}
			if !clusterNamePattern.MatchString(name) {
				return fmt.Errorf("--name %q: a cluster name is lowercase letters, digits and -, starts with a letter, and is at most 50 characters", name)
			}
			if region != "" && !regionPattern.MatchString(region) {
				return fmt.Errorf("--region %q is not an AWS region", region)
			}
			client, err := cub.Preflight(cmd.Context())
			if err != nil {
				return err
			}
			r, err := runSetCluster(cmd.Context(), client, args[0], name, region, nodeRoleARN, changeDesc, dryRun)
			if err != nil {
				return err
			}
			if done, err := managerkit.Render(cmd.OutOrStdout(), output, r); done || err != nil {
				return err
			}
			printSetCluster(cmd, r)
			write.WriteUnitDiffs(cmd.OutOrStdout(), "set-cluster", r.Diffs)
			return nil
		},
	}
	addOutputFlag(cmd, &output)
	commit.Bind(cmd)
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "the cluster's name (required)")
	f.StringVar(&region, "region", "", "the cluster's AWS region (default: the Space's)")
	f.StringVar(&nodeRoleARN, "auto-node-role-arn", "", "literal ARN for Auto Mode's computeConfig.nodeRoleArn; by default the base's ARN, with the role named after the new cluster")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

func runSetCluster(ctx context.Context, client *cubapi.Client, spaceArg, name, region, nodeRoleARN, changeDesc string, dryRun bool) (setClusterReport, error) {
	r := setClusterReport{Command: "set-cluster", Name: name, DryRun: dryRun}
	sp, err := cubapi.ResolveSpace(ctx, client, cubapi.ParseRef(spaceArg), cubapi.ResolveOpts{})
	if err != nil {
		return r, fmt.Errorf("resolve space %s: %w", spaceArg, err)
	}
	space := sp.Space
	r.Space = space.Slug
	inSpace := fmt.Sprintf("SpaceID = '%s'", space.SpaceID.String())

	units, err := cubapi.ListUnits(ctx, client, cubapi.NewWhere(inSpace), cubapi.ListOpts{})
	if err != nil {
		return r, err
	}
	if len(units) == 0 {
		return r, fmt.Errorf("space %s has no Units", space.Slug)
	}
	var baseSpaceID *goclientnew.UUID
	for _, u := range units {
		if u.Unit == nil {
			continue
		}
		if u.Unit.LastReleasedRevisionNum > 0 {
			return r, fmt.Errorf("refused: %s/%s has been released, and a cluster's name and region are its identity in AWS: "+
				"changing them replaces the cluster. set-cluster is for a cluster Space that has not been released", space.Slug, u.Unit.Slug)
		}
		if u.Unit.UpstreamUnitID != nil {
			r.Guarded = true
			if baseSpaceID == nil {
				baseSpaceID = u.Unit.UpstreamSpaceID
			}
		}
	}

	// The base's own resources, canonical or not, say what the cluster is called now.
	snap, err := snapshot.Load(ctx, client, inSpace)
	if err != nil {
		return r, err
	}
	var control *eks.ClusterEntity
	for _, cs := range eks.BuildFleet(snap.Resources) {
		if cs.Control == nil {
			continue
		}
		if control != nil {
			return r, fmt.Errorf("space %s holds more than one EKS Cluster", space.Slug)
		}
		control = cs.Control
	}
	if control == nil {
		return r, fmt.Errorf("space %s holds no EKS Cluster", space.Slug)
	}
	r.OldName, r.OldRegion, r.Region = control.Name, control.Region, control.Region
	if region != "" {
		r.Region = region
	}

	// A Unit a promotion added to a variant after set-cluster ran has the base's names and region,
	// not the variant's former ones, so a variant is renamed from both.
	oldNames, oldRegions := []string{r.OldName}, []string{r.OldRegion}
	if baseSpaceID != nil {
		base, err := cubapi.ResolveSpace(ctx, client, cubapi.ParseRef(baseSpaceID.String()), cubapi.ResolveOpts{})
		if err != nil {
			return r, fmt.Errorf("resolve the base of %s: %w", space.Slug, err)
		}
		oldNames = append(oldNames, base.Space.Labels["Cluster"])
		oldRegions = append(oldRegions, base.Space.Labels["Region"])
	}
	oldNames, oldRegions = others(oldNames, r.Name), others(oldRegions, r.Region)

	var fns []api.FunctionInvocation
	for _, old := range oldNames {
		fns = append(fns, api.FunctionInvocation{FunctionName: "set-name-prefix", Arguments: []api.FunctionArgument{
			{ParameterName: "name-prefix", Value: r.Name},
			{ParameterName: "old-name-prefix", Value: old},
		}})
	}
	if expr := setClusterExpression(oldNames, r.Name, oldRegions, r.Region, nodeRoleARN); expr != "" {
		fns = append(fns, api.FunctionInvocation{FunctionName: "set-yq", Arguments: []api.FunctionArgument{
			{ParameterName: "yq-expression", Value: expr},
		}})
	}
	if len(fns) == 0 {
		return r, nil
	}

	ch := write.Change(changeDesc, dryRun)
	if r.Guarded {
		ch.Guards = variantGuard
		ch.Clearance = append(ch.Clearance, goclientnew.ClearanceRequirement{
			Key: api.GuardKeyOverride, Operator: string(api.ClearanceOperatorIn), Values: []string{api.GuardOverrideUpstream},
		})
	}
	res, err := cubapi.InvokeFunctions(ctx, client, fns, cubapi.Selector{Where: inSpace}, ch)
	if err != nil {
		return r, err
	}
	for _, o := range res.Outcomes {
		if o.HasMutations {
			r.Mutated++
		}
	}
	r.Diffs = write.Diffs(res)
	if dryRun {
		return r, nil
	}
	return r, setClusterLabels(ctx, client, space, inSpace, r.Name, r.Region)
}

// others returns the distinct non-empty values other than current.
func others(values []string, current string) []string {
	var out []string
	for _, v := range values {
		if v != "" && v != current && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// setClusterExpression is the set-yq expression for what set-name-prefix does not rename: the
// labels the generator gives resources and the selectors that match them, the Cluster and Name
// tags, Auto Mode's node role ARN, and, when the region changes, every resource's region and
// availability zone. Like set-name-prefix, when the new name extends an old one, it leaves a value
// that already has the new name alone, so a second run changes nothing. Otherwise a renamed value
// no longer has the old name, and the guard would stop a shortening from renaming anything. Names
// and regions are validated, so they need no escaping in a regular expression.
func setClusterExpression(oldNames []string, name string, oldRegions []string, region, nodeRoleARN string) string {
	q := strconv.Quote
	var parts []string
	for _, old := range oldNames {
		tagGuard, arnGuard := "", ""
		if strings.HasPrefix(name, old+"-") {
			tagGuard = fmt.Sprintf(` | select(test(%s) | not)`, q("^"+name+"([-.]|$)"))
			arnGuard = fmt.Sprintf(` | select(test(%s) | not)`, q(":role/"+name+"-"))
		}
		parts = append(parts,
			fmt.Sprintf(`(select(.metadata.labels.cluster == %s) | .metadata.labels.cluster) = %s`, q(old), q(name)),
			fmt.Sprintf(`(.. | select(tag == "!!map") | select(.matchLabels.cluster == %s) | .matchLabels.cluster) = %s`, q(old), q(name)),
			fmt.Sprintf(`(select(.spec.forProvider.tags.Cluster == %s) | .spec.forProvider.tags.Cluster) = %s`, q(old), q(name)),
			fmt.Sprintf(`(select(.spec.forProvider.tags.Name != null) | .spec.forProvider.tags.Name%s) |= sub(%s; %s)`,
				tagGuard, q("^"+old+"([-.]|$)"), q(name+"${1}")),
		)
		if nodeRoleARN == "" {
			parts = append(parts, fmt.Sprintf(
				`(select(.spec.forProvider.computeConfig.nodeRoleArn != null) | .spec.forProvider.computeConfig.nodeRoleArn%s) |= sub(%s; %s)`,
				arnGuard, q(":role/"+old+"-"), q(":role/"+name+"-")))
		}
	}
	if nodeRoleARN != "" {
		parts = append(parts, fmt.Sprintf(
			`(select(.spec.forProvider.computeConfig != null) | .spec.forProvider.computeConfig.nodeRoleArn) = %s`, q(nodeRoleARN)))
	}
	if len(oldRegions) > 0 {
		parts = append(parts, fmt.Sprintf(`(select(.spec.forProvider.region != null) | .spec.forProvider.region) = %s`, q(region)))
	}
	for _, old := range oldRegions {
		parts = append(parts, fmt.Sprintf(
			`(select(.spec.forProvider.availabilityZone != null) | .spec.forProvider.availabilityZone) |= sub(%s; %s)`,
			q("^"+old), q(region)))
	}
	return strings.Join(parts, " | ")
}

// setClusterLabels labels the Space, and each of its Units, with the cluster it now describes.
func setClusterLabels(ctx context.Context, client *cubapi.Client, space *goclientnew.Space, inSpace, name, region string) error {
	spacePatch := fmt.Sprintf(`{"Labels": {"Cluster": %s, "Region": %s}}`, strconv.Quote(name), strconv.Quote(region))
	spaceRes, err := client.API.PatchSpaceWithBodyWithResponse(ctx, space.SpaceID, &goclientnew.PatchSpaceParams{},
		"application/merge-patch+json", strings.NewReader(spacePatch))
	if cubapi.IsAPIError(err, spaceRes) {
		return fmt.Errorf("label space %s: %w", space.Slug, cubapi.InterpretErrorGeneric(err, spaceRes))
	}
	unitPatch := fmt.Sprintf(`{"Labels": {"cluster": %s}}`, strconv.Quote(name))
	unitRes, err := client.API.BulkPatchUnitsWithBodyWithResponse(ctx, &goclientnew.BulkPatchUnitsParams{Where: &inSpace},
		"application/merge-patch+json", strings.NewReader(unitPatch))
	if cubapi.IsAPIError(err, unitRes) {
		return fmt.Errorf("label the Units of %s: %w", space.Slug, cubapi.InterpretErrorGeneric(err, unitRes))
	}
	return nil
}

func printSetCluster(cmd *cobra.Command, r setClusterReport) {
	out := cmd.OutOrStdout()
	if r.OldName == r.Name && r.OldRegion == r.Region && r.Mutated == 0 {
		fprintln(out, fmt.Sprintf("%s already describes cluster %s in %s. No change needed.", r.Space, r.Name, r.Region))
		return
	}
	fprintln(out, fmt.Sprintf("Cluster %s in %s -> %s in %s", r.OldName, r.OldRegion, r.Name, r.Region))
	if r.Guarded {
		fprintln(out, "Guarded with Override=Upstream, so promotions from the base keep them.")
	}
	if r.DryRun {
		fprintln(out, fmt.Sprintf("Dry run — %d Unit(s) of %s would change. Re-run with --commit --change-desc \"…\" to write.", r.Mutated, r.Space))
		return
	}
	fprintln(out, fmt.Sprintf("Changed %d Unit(s) of %s, and labeled it Cluster=%s, Region=%s.", r.Mutated, r.Space, r.Name, r.Region))
	fprintln(out, fmt.Sprintf("Roll out with: cub release publish %s", r.Space))
}
