// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"go/token"
	"go/types"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/crossplane/upjet/v2/pkg/config"
)

func TestImmutablePaths(t *testing.T) {
	pkg := types.NewPackage("example.com/apis/v1beta1", "v1beta1")
	str := types.NewPointer(types.Typ[types.String])
	field := func(name string, typ types.Type) *types.Var {
		return types.NewField(token.NoPos, pkg, name, typ, false)
	}
	named := func(name string, fields []*types.Var, tags []string) *types.Named {
		return types.NewNamed(types.NewTypeName(token.NoPos, pkg, name, nil), types.NewStruct(fields, tags), nil)
	}

	subnetIDs := field("SubnetIds", types.NewSlice(str))
	vpcConfig := named("VPCConfigParameters", []*types.Var{subnetIDs}, []string{`json:"subnetIds,omitempty" tf:"subnet_ids,omitempty"`})
	// A field recorded as immutable whose parent is observation-only: its
	// type is not reachable from the parameters type.
	zone := field("Zone", str)
	_ = named("StatusParameters", []*types.Var{zone}, []string{`json:"zone,omitempty"`})

	engine := field("Engine", str)
	renamed := field("Engine2", str)
	secret := field("ClientSecretRefSecretRef", types.NewPointer(types.Typ[types.String]))
	vpc := field("VPCConfig", types.NewSlice(vpcConfig))
	kms := field("KMSKeyID", str)
	mutable := field("Description", str)
	skipped := field("Hidden", str)
	params := named("ClusterParameters",
		[]*types.Var{engine, renamed, secret, vpc, kms, mutable, skipped},
		[]string{
			`json:"engine,omitempty" tf:"engine,omitempty"`,
			`json:"renamed,omitempty" tf:"engine2,omitempty"`,
			`json:"clientSecretRefSecretRef,omitempty" tf:"-"`,
			`json:"vpcConfig,omitempty" tf:"vpc_config,omitempty"`,
			`json:"kmsKeyId,omitempty" tf:"kms_key_id,omitempty"`,
			`json:"description,omitempty" tf:"description,omitempty"`,
			`json:"-"`,
		})

	g := NewBuilder(pkg, CRDScopeCluster)
	for _, f := range []*types.Var{engine, renamed, secret, subnetIDs, zone, skipped} {
		g.addImmutableField(f, config.ImmutabilityAlways)
	}
	g.addImmutableField(kms, config.ImmutabilityConditional)
	// A field that is not immutable is not recorded.
	g.addImmutableField(mutable, "")

	got := g.immutablePaths(params)
	wantAlways := []string{
		"spec.forProvider.clientSecretRefSecretRef",
		"spec.forProvider.engine",
		"spec.forProvider.renamed",
		"spec.forProvider.vpcConfig[*].subnetIds",
	}
	if diff := cmp.Diff(wantAlways, sortedPaths(got[config.ImmutabilityAlways])); diff != "" {
		t.Errorf("immutable fields: -want, +got:\n%s", diff)
	}
	wantConditional := []string{"spec.forProvider.kmsKeyId"}
	if diff := cmp.Diff(wantConditional, sortedPaths(got[config.ImmutabilityConditional])); diff != "" {
		t.Errorf("conditionally immutable fields: -want, +got:\n%s", diff)
	}
}

func TestBuildImmutableFields(t *testing.T) {
	r := config.DefaultResource("test_resource", &schema.Resource{
		Schema: map[string]*schema.Schema{
			"engine": {Type: schema.TypeString, Required: true, ForceNew: true},
			// A sensitive argument whose own name ends in "_ref".
			"client_secret_ref": {Type: schema.TypeString, Optional: true, Sensitive: true, ForceNew: true},
			"renamed_field": {
				Type: schema.TypeString, Optional: true, ForceNew: true,
				Description: "+upjet:crd:field:JSONTag=customName,omitempty",
			},
			"vpc_config": {
				Type: schema.TypeList, Optional: true, MaxItems: 1,
				Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"subnet_ids": {Type: schema.TypeSet, Required: true, ForceNew: true, Elem: &schema.Schema{Type: schema.TypeString}},
				}},
			},
			// An observation-only block with an optional ForceNew child.
			"status_block": {
				Type: schema.TypeList, Computed: true,
				Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"zone": {Type: schema.TypeString, Optional: true, ForceNew: true},
				}},
			},
		},
	}, nil, nil)
	r.Kind = ""
	r.ImmutableFields = map[string]config.ImmutabilityKind{
		"engine":                config.ImmutabilityAlways,
		"client_secret_ref":     config.ImmutabilityAlways,
		"renamed_field":         config.ImmutabilityAlways,
		"vpc_config.subnet_ids": config.ImmutabilityAlways,
		"status_block.zone":     config.ImmutabilityAlways,
	}

	g, err := NewBuilder(types.NewPackage("example", ""), CRDScopeCluster).Build(r)
	if err != nil {
		t.Fatalf("Build(...): unexpected error: %v", err)
	}
	want := []string{
		"spec.forProvider.clientSecretRefSecretRef",
		"spec.forProvider.customName",
		"spec.forProvider.engine",
		"spec.forProvider.vpcConfig[*].subnetIds",
	}
	if diff := cmp.Diff(want, g.ImmutableFields); diff != "" {
		t.Errorf("Build(...): -want ImmutableFields, +got ImmutableFields:\n%s\nforProvider: %s", diff, g.ForProviderType.Obj().String())
	}
	if len(g.ConditionallyImmutableFields) != 0 {
		t.Errorf("Build(...): unexpected ConditionallyImmutableFields: %v", g.ConditionallyImmutableFields)
	}
}
