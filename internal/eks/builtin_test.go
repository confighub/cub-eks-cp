// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package eks

import (
	"strings"
	"testing"

	"github.com/confighub/sdk/configkit/k8skit"
	api "github.com/confighub/sdk/core/function/api"
)

// builtinTiers are the disruption tiers ConfigHub declares for the provider's
// types, by resource type and then by path with list wildcards dropped, so a
// path compares with a rule whatever the shape of the version.
func builtinTiers(t *testing.T) map[api.ResourceType]map[string]Disruption {
	t.Helper()
	tiers := map[api.ResourceType]map[string]Disruption{}
	for level, attribute := range map[Disruption]api.AttributeName{
		DisruptionReplaceCluster: "disruption-critical",
		DisruptionReplace:        "disruption-high",
		DisruptionRolling:        "disruption-medium",
		DisruptionLow:            "disruption-low",
	} {
		for resourceType, paths := range k8skit.DeclaredAttributePaths(attribute) {
			if !strings.Contains(string(resourceType), ".upbound.io/") {
				continue
			}
			if tiers[resourceType] == nil {
				tiers[resourceType] = map[string]Disruption{}
			}
			for _, path := range paths {
				tiers[resourceType][strings.ReplaceAll(path, ".*", "")] = level
			}
		}
	}
	if len(tiers) == 0 {
		t.Fatal("the SDK declares no disruption tiers for the Crossplane AWS types")
	}
	return tiers
}

// plan grades a change with disruptionTable, and ConfigHub's vet-disruption with
// its built-in declarations. They are kept together here, both ways: every path
// ConfigHub declares, and each of its reference companions, grades the same in
// plan; and every rule in the table is declared, at its tier, on every version of
// its type in both the cluster-scoped and the namespaced group.
func TestDisruptionTableMatchesBuiltins(t *testing.T) {
	tiers := builtinTiers(t)

	for resourceType, paths := range tiers {
		for path, level := range paths {
			if got := ClassifyPath(string(resourceType), path).Disruption; got != level {
				t.Errorf("%s %s: ConfigHub declares %q, plan grades %q", resourceType, path, level, got)
			}
		}
	}

	for groupKind, rules := range disruptionTable {
		graded := false
		for _, rule := range rules {
			graded = graded || rule.path != "metadata.name"
		}
		if !graded {
			continue
		}
		group, kind, _ := strings.Cut(groupKind, "/")
		namespacedGroup := strings.Replace(group, ".aws.", ".aws.m.", 1)
		declared := 0
		for resourceType, paths := range tiers {
			parts := strings.Split(string(resourceType), "/")
			if parts[2] != kind || (parts[0] != group && parts[0] != namespacedGroup) {
				continue
			}
			declared++
			for _, rule := range rules {
				if rule.path == "metadata.name" {
					continue
				}
				if got := paths[rule.path]; got != rule.level {
					t.Errorf("%s %s: plan grades %q, ConfigHub declares %q", resourceType, rule.path, rule.level, got)
				}
				for _, companion := range referenceCompanions(groupKind, rule.path) {
					if got := paths[companion]; got != rule.level {
						t.Errorf("%s %s: plan grades %q, ConfigHub declares %q", resourceType, companion, rule.level, got)
					}
				}
			}
		}
		if declared == 0 {
			t.Errorf("%s: ConfigHub declares no disruption tiers for it", groupKind)
		}
	}
}
