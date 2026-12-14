// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"go/types"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/crossplane/upjet/v2/pkg/config"
)

func TestAddImmutableField(t *testing.T) {
	g := NewBuilder(types.NewPackage("example.com/apis/v1beta1", "v1beta1"), CRDScopeCluster)
	fields := []*Field{
		// A top-level argument.
		{CRDPaths: []string{"engine"}, Immutable: config.ImmutabilityAlways},
		// A list of primitives nested in a block: the trailing wildcard is dropped.
		{CRDPaths: []string{"vpcConfig", "*", "subnetIds", "*"}, Immutable: config.ImmutabilityAlways},
		// A sensitive argument is generated as a secret reference.
		{CRDPaths: []string{"masterPassword"}, Sensitive: true, Immutable: config.ImmutabilityAlways},
		// A conditionally immutable argument.
		{CRDPaths: []string{"kmsKeyId"}, Immutable: config.ImmutabilityConditional},
		// A duplicate is recorded once.
		{CRDPaths: []string{"engine"}, Immutable: config.ImmutabilityAlways},
	}
	for _, f := range fields {
		g.addImmutableField(f)
	}
	wantAlways := []string{
		"spec.forProvider.engine",
		"spec.forProvider.masterPasswordSecretRef",
		"spec.forProvider.vpcConfig[*].subnetIds",
	}
	if diff := cmp.Diff(wantAlways, sortedPaths(g.immutableFields[config.ImmutabilityAlways])); diff != "" {
		t.Errorf("immutable fields: -want, +got:\n%s", diff)
	}
	wantConditional := []string{"spec.forProvider.kmsKeyId"}
	if diff := cmp.Diff(wantConditional, sortedPaths(g.immutableFields[config.ImmutabilityConditional])); diff != "" {
		t.Errorf("conditionally immutable fields: -want, +got:\n%s", diff)
	}
}
