// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

// Package version holds the cub-eks-cp build version. The value is overridden at
// release time via -ldflags "-X .../internal/version.Version=<v>".
package version

// Version is the cub-eks-cp version. "dev" for local builds.
var Version = "dev"
