// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

func TestSDKImmutableFields(t *testing.T) {
	cases := map[string]struct {
		reason string
		r      *schema.Resource
		want   map[string]ImmutabilityKind
	}{
		"NilResource": {
			reason: "A nil resource has no immutable fields.",
			want:   map[string]ImmutabilityKind{},
		},
		"TopLevelAndNested": {
			reason: "ForceNew arguments are reported at every nesting level, without wildcards, and computed-only attributes are skipped.",
			r: &schema.Resource{
				Schema: map[string]*schema.Schema{
					"name":   {Type: schema.TypeString, Required: true, ForceNew: true},
					"engine": {Type: schema.TypeString, Optional: true, Computed: true, ForceNew: true},
					"tags":   {Type: schema.TypeMap, Optional: true},
					"arn":    {Type: schema.TypeString, Computed: true, ForceNew: true},
					"vpc_config": {
						Type:     schema.TypeList,
						Required: true,
						Elem: &schema.Resource{
							Schema: map[string]*schema.Schema{
								"subnet_ids":         {Type: schema.TypeSet, Required: true, ForceNew: true, Elem: &schema.Schema{Type: schema.TypeString}},
								"security_group_ids": {Type: schema.TypeSet, Optional: true, Elem: &schema.Schema{Type: schema.TypeString}},
							},
						},
					},
				},
			},
			want: map[string]ImmutabilityKind{
				"name":                  ImmutabilityAlways,
				"engine":                ImmutabilityAlways,
				"vpc_config.subnet_ids": ImmutabilityAlways,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := sdkImmutableFields(tc.r)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nsdkImmutableFields(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestReplacementKind(t *testing.T) {
	always := func(_ context.Context, _ planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
		resp.RequiresReplace = true
	}
	cases := map[string]struct {
		reason string
		mods   []describer
		want   ImmutabilityKind
	}{
		"None": {
			reason: "No plan modifiers means no replacement.",
		},
		"OtherModifier": {
			reason: "A plan modifier that is not RequiresReplace does not make a field immutable.",
			mods:   []describer{stringplanmodifier.UseStateForUnknown()},
		},
		"RequiresReplace": {
			reason: "RequiresReplace always replaces the resource.",
			mods:   []describer{stringplanmodifier.RequiresReplace()},
			want:   ImmutabilityAlways,
		},
		"RequiresReplaceIfConfigured": {
			reason: "RequiresReplaceIfConfigured replaces the resource only under a condition.",
			mods:   []describer{stringplanmodifier.RequiresReplaceIfConfigured()},
			want:   ImmutabilityConditional,
		},
		"RequiresReplaceIf": {
			reason: "RequiresReplaceIf with a custom description is conditional, even if its function always returns true.",
			mods:   []describer{stringplanmodifier.RequiresReplaceIf(always, "custom", "custom")},
			want:   ImmutabilityConditional,
		},
		"AlwaysWins": {
			reason: "RequiresReplace together with a conditional modifier is always.",
			mods:   []describer{stringplanmodifier.RequiresReplaceIfConfigured(), stringplanmodifier.RequiresReplace()},
			want:   ImmutabilityAlways,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := replacementKind(context.Background(), tc.mods)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nreplacementKind(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// fakeFrameworkResource is a Terraform Plugin Framework resource that only
// serves a schema.
type fakeFrameworkResource struct {
	schema rschema.Schema
}

func (r fakeFrameworkResource) Metadata(_ context.Context, _ fwresource.MetadataRequest, resp *fwresource.MetadataResponse) {
	resp.TypeName = "fake_resource"
}

func (r fakeFrameworkResource) Schema(_ context.Context, _ fwresource.SchemaRequest, resp *fwresource.SchemaResponse) {
	resp.Schema = r.schema
}

func (r fakeFrameworkResource) Create(context.Context, fwresource.CreateRequest, *fwresource.CreateResponse) {
}

func (r fakeFrameworkResource) Read(context.Context, fwresource.ReadRequest, *fwresource.ReadResponse) {
}

func (r fakeFrameworkResource) Update(context.Context, fwresource.UpdateRequest, *fwresource.UpdateResponse) {
}

func (r fakeFrameworkResource) Delete(context.Context, fwresource.DeleteRequest, *fwresource.DeleteResponse) {
}

func TestFrameworkImmutableFields(t *testing.T) {
	r := fakeFrameworkResource{schema: rschema.Schema{
		Attributes: map[string]rschema.Attribute{
			"name": rschema.StringAttribute{
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"kms_key_id": rschema.StringAttribute{
				Optional:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIfConfigured()},
			},
			"description": rschema.StringAttribute{
				Optional: true,
			},
			"id": rschema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"settings": rschema.SingleNestedAttribute{
				Optional: true,
				Attributes: map[string]rschema.Attribute{
					"zone": rschema.StringAttribute{
						Optional:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
				},
			},
			// Nested attributes in their pointer form are walked too.
			"pointer_settings": &rschema.SingleNestedAttribute{
				Optional: true,
				Attributes: map[string]rschema.Attribute{
					"zone": rschema.StringAttribute{
						Optional:      true,
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
				},
			},
			"pointer_list": &rschema.ListNestedAttribute{
				Optional: true,
				NestedObject: rschema.NestedAttributeObject{
					Attributes: map[string]rschema.Attribute{
						"region": rschema.StringAttribute{
							Optional:      true,
							PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
						},
					},
				},
			},
			// A RequiresReplace on the nested object makes the attribute
			// itself immutable.
			"targets": rschema.ListNestedAttribute{
				Optional: true,
				NestedObject: rschema.NestedAttributeObject{
					PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
					Attributes: map[string]rschema.Attribute{
						"host": rschema.StringAttribute{Optional: true},
					},
				},
			},
			// An unconditional object modifier wins over a conditional
			// set modifier.
			"rules": rschema.SetNestedAttribute{
				Optional:      true,
				PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplaceIfConfigured()},
				NestedObject: rschema.NestedAttributeObject{
					PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
					Attributes: map[string]rschema.Attribute{
						"port": rschema.Int64Attribute{Optional: true},
					},
				},
			},
			// A computed-only attribute is skipped whatever its modifiers.
			"computed_targets": rschema.ListNestedAttribute{
				Computed: true,
				NestedObject: rschema.NestedAttributeObject{
					PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
					Attributes: map[string]rschema.Attribute{
						"host": rschema.StringAttribute{Computed: true},
					},
				},
			},
		},
		Blocks: map[string]rschema.Block{
			"network": rschema.ListNestedBlock{
				NestedObject: rschema.NestedBlockObject{
					Attributes: map[string]rschema.Attribute{
						"subnet_id": rschema.StringAttribute{
							Required:      true,
							PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
						},
					},
				},
			},
			"pointer_network": &rschema.ListNestedBlock{
				NestedObject: rschema.NestedBlockObject{
					Attributes: map[string]rschema.Attribute{
						"subnet_id": rschema.StringAttribute{
							Required:      true,
							PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
						},
					},
				},
			},
			"endpoints": rschema.SetNestedBlock{
				NestedObject: rschema.NestedBlockObject{
					PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplaceIfConfigured()},
					Attributes: map[string]rschema.Attribute{
						"url": rschema.StringAttribute{Optional: true},
					},
				},
			},
			"pointer_single": &rschema.SingleNestedBlock{
				PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
				Attributes: map[string]rschema.Attribute{
					"mode": rschema.StringAttribute{Optional: true},
				},
			},
		},
	}}
	want := map[string]ImmutabilityKind{
		"name":                      ImmutabilityAlways,
		"kms_key_id":                ImmutabilityConditional,
		"settings.zone":             ImmutabilityAlways,
		"pointer_settings.zone":     ImmutabilityAlways,
		"pointer_list.region":       ImmutabilityAlways,
		"targets":                   ImmutabilityAlways,
		"rules":                     ImmutabilityAlways,
		"network.subnet_id":         ImmutabilityAlways,
		"pointer_network.subnet_id": ImmutabilityAlways,
		"endpoints":                 ImmutabilityConditional,
		"pointer_single":            ImmutabilityAlways,
	}
	got, err := frameworkImmutableFields(context.Background(), "fake_resource", r)
	if err != nil {
		t.Fatalf("frameworkImmutableFields(...): unexpected error: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("frameworkImmutableFields(...): -want, +got:\n%s", diff)
	}
}
