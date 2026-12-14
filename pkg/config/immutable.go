// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"reflect"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/pkg/errors"

	"github.com/crossplane/upjet/v2/pkg/schema/traverser"
)

// ImmutabilityKind says how a change to a Terraform argument affects the
// external resource.
type ImmutabilityKind string

const (
	// ImmutabilityAlways means that any change to the argument makes
	// Terraform destroy and recreate the external resource. In the Plugin
	// SDK this is ForceNew; in the Plugin Framework it is the RequiresReplace
	// plan modifier.
	ImmutabilityAlways ImmutabilityKind = "always"
	// ImmutabilityConditional means that a change to the argument makes
	// Terraform destroy and recreate the external resource only under some
	// condition that cannot be known when the code is generated, as with
	// the Plugin Framework's RequiresReplaceIf and
	// RequiresReplaceIfConfigured plan modifiers.
	ImmutabilityConditional ImmutabilityKind = "conditional"
)

const (
	// AnnotationKeyImmutableFields is the prefix of the CRD annotation
	// that lists, for one API version, the spec.forProvider fields whose
	// change always replaces the external resource. The full key is the
	// prefix, a dot and the version, e.g.
	// "upjet.crossplane.io/immutable-fields.v1beta1", and the value is a
	// comma-separated list of field paths with [*] for list elements, e.g.
	// "spec.forProvider.engine,spec.forProvider.vpcConfig[*].subnetIds".
	// Only the field itself is listed; for a field with a cross-resource
	// reference, its generated Ref and Selector fields are just as
	// immutable.
	AnnotationKeyImmutableFields = "upjet.crossplane.io/immutable-fields"
	// AnnotationKeyConditionallyImmutableFields is the prefix of the CRD
	// annotation that lists, for one API version, the spec.forProvider
	// fields whose change replaces the external resource only under a
	// condition, in the same format as AnnotationKeyImmutableFields.
	AnnotationKeyConditionallyImmutableFields = "upjet.crossplane.io/conditionally-immutable-fields"
)

// frameworkRequiresReplaceDescription is the description every
// terraform-plugin-framework <type>planmodifier.RequiresReplace() modifier
// returns. RequiresReplace is RequiresReplaceIf with a condition that is
// always true, and this description is the only thing that tells the two
// apart without running the modifier.
const frameworkRequiresReplaceDescription = "If the value of this attribute changes, Terraform will destroy and recreate the resource."

// frameworkRequiresReplaceIfType is the name of the unexported type that
// every terraform-plugin-framework <type>planmodifier.RequiresReplaceIf
// returns, and so also RequiresReplace and RequiresReplaceIfConfigured.
const frameworkRequiresReplaceIfType = "requiresReplaceIfModifier"

// sdkImmutableFields returns the arguments of a Terraform Plugin SDK
// resource that are marked ForceNew, keyed by their Terraform field path
// without wildcards, e.g. "vpc_config.subnet_ids". Attributes that are only
// computed are skipped, because they cannot be set in a spec.
func sdkImmutableFields(r *schema.Resource) map[string]ImmutabilityKind {
	out := map[string]ImmutabilityKind{}
	if r == nil {
		return out
	}
	walkSDKSchema(r.SchemaMap(), nil, out)
	return out
}

func walkSDKSchema(m map[string]*schema.Schema, prefix []string, out map[string]ImmutabilityKind) {
	for name, s := range m {
		if s == nil {
			continue
		}
		path := append(append(make([]string, 0, len(prefix)+1), prefix...), name)
		if s.ForceNew && (s.Required || s.Optional) {
			out[traverser.FieldPath(path)] = ImmutabilityAlways
		}
		if elem, ok := s.Elem.(*schema.Resource); ok {
			walkSDKSchema(elem.SchemaMap(), path, out)
		}
	}
}

// frameworkImmutableFields returns the arguments of a Terraform Plugin
// Framework resource that carry a RequiresReplace or RequiresReplaceIf plan
// modifier, keyed by their Terraform field path without wildcards.
// Replacement that a provider implements in a plan modifier of its own, or
// in ModifyPlan, is not visible here and has to be configured on the
// Resource by hand.
func frameworkImmutableFields(ctx context.Context, name string, r fwresource.Resource) (map[string]ImmutabilityKind, error) {
	out := map[string]ImmutabilityKind{}
	if r == nil {
		return out, nil
	}
	resp := fwresource.SchemaResponse{}
	r.Schema(ctx, fwresource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		return nil, errors.Errorf("failed to retrieve framework schema for resource %q: %v", name, resp.Diagnostics)
	}
	walkFrameworkAttributes(ctx, resp.Schema.Attributes, nil, out)
	walkFrameworkBlocks(ctx, resp.Schema.Blocks, nil, out)
	return out, nil
}

func walkFrameworkAttributes(ctx context.Context, attrs map[string]rschema.Attribute, prefix []string, out map[string]ImmutabilityKind) {
	for name, a := range attrs {
		if a == nil {
			continue
		}
		path := append(append(make([]string, 0, len(prefix)+1), prefix...), name)
		// Attributes that are only computed cannot be set in a spec.
		if a.IsRequired() || a.IsOptional() {
			if k := replacementKind(ctx, attributePlanModifiers(a)); k != "" {
				out[traverser.FieldPath(path)] = k
			}
		}
		switch t := a.(type) {
		case rschema.SingleNestedAttribute:
			walkFrameworkAttributes(ctx, t.Attributes, path, out)
		case rschema.ListNestedAttribute:
			walkFrameworkAttributes(ctx, t.NestedObject.Attributes, path, out)
		case rschema.SetNestedAttribute:
			walkFrameworkAttributes(ctx, t.NestedObject.Attributes, path, out)
		case rschema.MapNestedAttribute:
			walkFrameworkAttributes(ctx, t.NestedObject.Attributes, path, out)
		}
	}
}

func walkFrameworkBlocks(ctx context.Context, blocks map[string]rschema.Block, prefix []string, out map[string]ImmutabilityKind) {
	for name, b := range blocks {
		if b == nil {
			continue
		}
		path := append(append(make([]string, 0, len(prefix)+1), prefix...), name)
		var mods []any
		switch t := b.(type) {
		case rschema.SingleNestedBlock:
			for _, m := range t.PlanModifiers {
				mods = append(mods, m)
			}
			walkFrameworkAttributes(ctx, t.Attributes, path, out)
			walkFrameworkBlocks(ctx, t.Blocks, path, out)
		case rschema.ListNestedBlock:
			for _, m := range t.PlanModifiers {
				mods = append(mods, m)
			}
			walkFrameworkAttributes(ctx, t.NestedObject.Attributes, path, out)
			walkFrameworkBlocks(ctx, t.NestedObject.Blocks, path, out)
		case rschema.SetNestedBlock:
			for _, m := range t.PlanModifiers {
				mods = append(mods, m)
			}
			walkFrameworkAttributes(ctx, t.NestedObject.Attributes, path, out)
			walkFrameworkBlocks(ctx, t.NestedObject.Blocks, path, out)
		}
		if k := replacementKind(ctx, mods); k != "" {
			out[traverser.FieldPath(path)] = k
		}
	}
}

// attributePlanModifiers returns the plan modifiers of a framework
// attribute, whatever its type.
func attributePlanModifiers(a rschema.Attribute) []any { //nolint:gocyclo // one case per attribute type
	var mods []any
	switch t := a.(type) {
	case interface{ StringPlanModifiers() []planmodifier.String }:
		for _, m := range t.StringPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ BoolPlanModifiers() []planmodifier.Bool }:
		for _, m := range t.BoolPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ Int64PlanModifiers() []planmodifier.Int64 }:
		for _, m := range t.Int64PlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ Int32PlanModifiers() []planmodifier.Int32 }:
		for _, m := range t.Int32PlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ Float64PlanModifiers() []planmodifier.Float64 }:
		for _, m := range t.Float64PlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ Float32PlanModifiers() []planmodifier.Float32 }:
		for _, m := range t.Float32PlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ NumberPlanModifiers() []planmodifier.Number }:
		for _, m := range t.NumberPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ ListPlanModifiers() []planmodifier.List }:
		for _, m := range t.ListPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ SetPlanModifiers() []planmodifier.Set }:
		for _, m := range t.SetPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ MapPlanModifiers() []planmodifier.Map }:
		for _, m := range t.MapPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ ObjectPlanModifiers() []planmodifier.Object }:
		for _, m := range t.ObjectPlanModifiers() {
			mods = append(mods, m)
		}
	case interface{ DynamicPlanModifiers() []planmodifier.Dynamic }:
		for _, m := range t.DynamicPlanModifiers() {
			mods = append(mods, m)
		}
	}
	return mods
}

type describer interface {
	Description(context.Context) string
}

// replacementKind reports whether the given plan modifiers make Terraform
// replace the resource: always for RequiresReplace, conditional for
// RequiresReplaceIf and RequiresReplaceIfConfigured, and "" otherwise.
func replacementKind(ctx context.Context, mods []any) ImmutabilityKind {
	var kind ImmutabilityKind
	for _, m := range mods {
		if t := reflect.TypeOf(m); t == nil || t.Name() != frameworkRequiresReplaceIfType {
			continue
		}
		d, ok := m.(describer)
		if ok && d.Description(ctx) == frameworkRequiresReplaceDescription {
			return ImmutabilityAlways
		}
		kind = ImmutabilityConditional
	}
	return kind
}
