// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

// Package cli wires cub-eks-cp's cobra commands. It works identically whether run
// as `cub-eks-cp ...` standalone or as `cub eks-cp ...` via the cub plugin protocol;
// the only difference is cosmetic — cub sets CUB_PLUGIN=1 in the environment,
// which we surface in user-facing follow-up suggestions via InvocationName.
package cli

import (
	"os"

	"github.com/spf13/cobra"
)

// invokedAsPlugin reports whether the binary was launched by `cub eks-cp`.
func invokedAsPlugin() bool {
	return os.Getenv("CUB_PLUGIN") == "1"
}

// InvocationName is the command name to print in user-facing follow-up
// instructions. It returns "cub eks-cp" when launched via the cub plugin protocol
// so the operator can copy-paste the suggestion back into their shell;
// otherwise it returns os.Args[0] verbatim (e.g. "bin/cub-eks-cp", "cub-eks-cp").
// Falls back to "cub-eks-cp" if os.Args is empty.
func InvocationName() string {
	if invokedAsPlugin() {
		return "cub eks-cp"
	}
	if len(os.Args) > 0 && os.Args[0] != "" {
		return os.Args[0]
	}
	return "cub-eks-cp"
}

// NewRoot builds the root cobra command with all subcommands attached.
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "cub-eks-cp",
		Short: "Manage AWS EKS clusters as Crossplane managed resources across a ConfigHub fleet",
		Long: `cub-eks-cp manages AWS EKS clusters as data: the control plane, node capacity,
addons, access entries, and the VPC and IAM resources a cluster needs — stored
as ConfigHub Units containing Crossplane managed resources, across a fleet of
cluster-Spaces. It is designed for use by an AI agent in a terminal, and follows
the conventions of cub-manage, which manages the Kubernetes configuration that
runs on such clusters.

The command shape is eksctl's; the substrate is not. eksctl's config file is an
input to a one-shot run and the real state lives in CloudFormation. A Crossplane
managed resource IS the desired state, continuously reconciled — and ConfigHub
makes that state a versioned, fleet-queryable, promotable, gated source of
record. So a control-plane upgrade becomes a promotion, and a nodegroup scale
becomes a Unit mutation with a diff and a revision.

The differentiated capability is 'plan'. Crossplane does not replace a resource
when an immutable field changes — it refuses the update and retries forever,
leaving the Unit committed, applied, and permanently inert. cub-eks-cp grades every
pending change as in-place, rolling, or a replacement, so that divergence is
caught at the source of record instead of in a controller log.

Read commands ('snapshot', 'list', 'get', 'versions', 'plan', 'findings') default
to JSON. Write commands ('create', 'scale', 'upgrade', 'replace-nodegroup',
'fleet-edit', 'guardrails', 'attributes') are dry-run unless given --commit, and
create and edit Units without publishing them.

ConfigHub I/O uses your existing cub session — run 'cub auth login' first if you
are not signed in.`,
		SilenceUsage: true,
	}
	root.AddCommand(
		// Read / inventory
		newSnapshotCmd(),
		newListCmd(),
		newGetCmd(),
		newVersionsCmd(),
		newPlanCmd(),
		newFindingsCmd(),
		// Write (config-as-data generation; dry-run unless --commit)
		newCreateCmd(),
		newScaleCmd(),
		newUpgradeCmd(),
		newReplaceNodeGroupCmd(),
		// Fleet ops + enforcement
		newFleetEditCmd(),
		newGuardrailsCmd(),
		newAttributesCmd(),
		// Diagnostics
		newPreflightCmd(),
		newVersionCmd(),
	)
	return root
}
