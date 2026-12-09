// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"strings"
	"testing"
)

func TestSetClusterExpression(t *testing.T) {
	if got := setClusterExpression(nil, "base", nil, "us-east-1", ""); got != "" {
		t.Errorf("nothing to change: %q, want empty", got)
	}

	renamed := setClusterExpression([]string{"base"}, "prod-eu-1", nil, "us-east-1", "")
	for _, want := range []string{
		`.metadata.labels.cluster == "base"`,
		`.matchLabels.cluster == "base"`,
		`.spec.forProvider.tags.Cluster == "base"`,
		`.tags.Name) |= sub("^base([-.]|$)"; "prod-eu-1${1}")`,
		`.nodeRoleArn) |= sub(":role/base-"; ":role/prod-eu-1-")`,
	} {
		if !strings.Contains(renamed, want) {
			t.Errorf("rename expression lacks %s:\n%s", want, renamed)
		}
	}
	if strings.Contains(renamed, ".region") {
		t.Errorf("a rename in the same region changes no region:\n%s", renamed)
	}

	// A new name that extends the old one: what already has the new name is left alone, so a second
	// run does not rename base-prod-vpc to base-prod-prod-vpc.
	extended := setClusterExpression([]string{"base"}, "base-prod", nil, "us-east-1", "")
	for _, want := range []string{
		`.tags.Name | select(test("^base-prod([-.]|$)") | not)) |= sub("^base([-.]|$)"; "base-prod${1}")`,
		`.nodeRoleArn | select(test(":role/base-prod-") | not)) |= sub(":role/base-"; ":role/base-prod-")`,
	} {
		if !strings.Contains(extended, want) {
			t.Errorf("extending expression lacks %s:\n%s", want, extended)
		}
	}
	if strings.Contains(renamed, "select(test(") {
		t.Errorf("a rename that does not extend the old name needs no guard, which would stop a shortening:\n%s", renamed)
	}

	moved := setClusterExpression(nil, "base", []string{"us-east-1"}, "eu-west-1", "")
	for _, want := range []string{
		`.spec.forProvider.region) = "eu-west-1"`,
		`sub("^us-east-1"; "eu-west-1")`,
	} {
		if !strings.Contains(moved, want) {
			t.Errorf("region expression lacks %s:\n%s", want, moved)
		}
	}
	if strings.Contains(moved, "cluster ==") {
		t.Errorf("a move without a rename renames nothing:\n%s", moved)
	}

	arn := "arn:aws:iam::111111111111:role/custom"
	explicit := setClusterExpression([]string{"base"}, "prod-eu-1", nil, "us-east-1", arn)
	if !strings.Contains(explicit, `.computeConfig.nodeRoleArn) = "`+arn+`"`) || strings.Contains(explicit, ":role/base-") {
		t.Errorf("an explicit node role ARN replaces the base's instead of renaming it:\n%s", explicit)
	}
}

func TestSetClusterNameAndRegionPatterns(t *testing.T) {
	for name, ok := range map[string]bool{
		"prod-us-1": true, "a": true, "Prod": false, "1prod": false, "prod_us": false,
		strings.Repeat("a", 50): true, strings.Repeat("a", 51): false,
	} {
		if clusterNamePattern.MatchString(name) != ok {
			t.Errorf("cluster name %q: valid = %v, want %v", name, !ok, ok)
		}
	}
	for region, ok := range map[string]bool{
		"us-east-1": true, "eu-west-2": true, "ap-southeast-1": true, "us-gov-west-1": true,
		"us-east": false, "US-EAST-1": false,
	} {
		if regionPattern.MatchString(region) != ok {
			t.Errorf("region %q: valid = %v, want %v", region, !ok, ok)
		}
	}
}

func TestOthers(t *testing.T) {
	got := others([]string{"prod-eu-1", "", "base", "base", "prod-eu-1"}, "prod-eu-1")
	if len(got) != 1 || got[0] != "base" {
		t.Errorf("others = %v, want [base]", got)
	}
}
