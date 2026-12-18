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
		children, objectMods := nestedAttribute(a)
		// Attributes that are only computed cannot be set in a spec.
		if a.IsRequired() || a.IsOptional() {
			// A RequiresReplace on the nested object applies to every
			// element, so it makes the attribute itself immutable.
			mods := append(attributePlanModifiers(a), objectMods...)
			if k := replacementKind(ctx, mods); k != "" {
				out[traverser.FieldPath(path)] = k
			}
		}
		walkFrameworkAttributes(ctx, children, path, out)
	}
}

// nestedAttribute returns the child attributes of a nested framework
// attribute, in its value or pointer form, and for list, set and map nested
// attributes the plan modifiers of the nested object. It returns nil for any
// other attribute.
func nestedAttribute(a rschema.Attribute) (map[string]rschema.Attribute, []describer) { //nolint:gocyclo // one case per nested attribute form
	var obj *rschema.NestedAttributeObject
	switch t := a.(type) {
	case rschema.SingleNestedAttribute:
		// Its own plan modifiers are object modifiers, which
		// attributePlanModifiers already returns.
		return t.Attributes, nil
	case *rschema.SingleNestedAttribute:
		if t == nil {
			return nil, nil
		}
		return t.Attributes, nil
	case rschema.ListNestedAttribute:
		obj = &t.NestedObject
	case *rschema.ListNestedAttribute:
		if t != nil {
			obj = &t.NestedObject
		}
	case rschema.SetNestedAttribute:
		obj = &t.NestedObject
	case *rschema.SetNestedAttribute:
		if t != nil {
			obj = &t.NestedObject
		}
	case rschema.MapNestedAttribute:
		obj = &t.NestedObject
	case *rschema.MapNestedAttribute:
		if t != nil {
			obj = &t.NestedObject
		}
	}
	if obj == nil {
		return nil, nil
	}
	return obj.Attributes, toDescribers(obj.PlanModifiers)
}

func walkFrameworkBlocks(ctx context.Context, blocks map[string]rschema.Block, prefix []string, out map[string]ImmutabilityKind) {
	for name, b := range blocks {
		if b == nil {
			continue
		}
		path := append(append(make([]string, 0, len(prefix)+1), prefix...), name)
		attrs, children, mods := nestedBlock(b)
		walkFrameworkAttributes(ctx, attrs, path, out)
		walkFrameworkBlocks(ctx, children, path, out)
		if k := replacementKind(ctx, mods); k != "" {
			out[traverser.FieldPath(path)] = k
		}
	}
}

// nestedBlock returns the attributes, the child blocks and the plan
// modifiers of a framework block, in its value or pointer form. For list
// and set blocks, the modifiers include those of the nested object, which
// apply to every element and so make the block itself immutable.
func nestedBlock(b rschema.Block) (map[string]rschema.Attribute, map[string]rschema.Block, []describer) { //nolint:gocyclo // one case per block form
	var mods []describer
	var obj *rschema.NestedBlockObject
	switch t := b.(type) {
	case rschema.SingleNestedBlock:
		return t.Attributes, t.Blocks, toDescribers(t.PlanModifiers)
	case *rschema.SingleNestedBlock:
		if t == nil {
			return nil, nil, nil
		}
		return t.Attributes, t.Blocks, toDescribers(t.PlanModifiers)
	case rschema.ListNestedBlock:
		mods, obj = toDescribers(t.PlanModifiers), &t.NestedObject
	case *rschema.ListNestedBlock:
		if t != nil {
			mods, obj = toDescribers(t.PlanModifiers), &t.NestedObject
		}
	case rschema.SetNestedBlock:
		mods, obj = toDescribers(t.PlanModifiers), &t.NestedObject
	case *rschema.SetNestedBlock:
		if t != nil {
			mods, obj = toDescribers(t.PlanModifiers), &t.NestedObject
		}
	}
	if obj == nil {
		return nil, nil, mods
	}
	return obj.Attributes, obj.Blocks, append(mods, toDescribers(obj.PlanModifiers)...)
}

// toDescribers converts a slice of typed plan modifiers, all of which
// describe themselves, into describers.
func toDescribers[M describer](ms []M) []describer {
	if len(ms) == 0 {
		return nil
	}
	out := make([]describer, 0, len(ms))
	for _, m := range ms {
		out = append(out, m)
	}
	return out
}

// attributePlanModifiers returns the plan modifiers of a framework
// attribute, whatever its type.
func attributePlanModifiers(a rschema.Attribute) []describer { //nolint:gocyclo // one case per attribute type
	switch t := a.(type) {
	case interface{ StringPlanModifiers() []planmodifier.String }:
		return toDescribers(t.StringPlanModifiers())
	case interface{ BoolPlanModifiers() []planmodifier.Bool }:
		return toDescribers(t.BoolPlanModifiers())
	case interface{ Int64PlanModifiers() []planmodifier.Int64 }:
		return toDescribers(t.Int64PlanModifiers())
	case interface{ Int32PlanModifiers() []planmodifier.Int32 }:
		return toDescribers(t.Int32PlanModifiers())
	case interface{ Float64PlanModifiers() []planmodifier.Float64 }:
		return toDescribers(t.Float64PlanModifiers())
	case interface{ Float32PlanModifiers() []planmodifier.Float32 }:
		return toDescribers(t.Float32PlanModifiers())
	case interface{ NumberPlanModifiers() []planmodifier.Number }:
		return toDescribers(t.NumberPlanModifiers())
	case interface{ ListPlanModifiers() []planmodifier.List }:
		return toDescribers(t.ListPlanModifiers())
	case interface{ SetPlanModifiers() []planmodifier.Set }:
		return toDescribers(t.SetPlanModifiers())
	case interface{ MapPlanModifiers() []planmodifier.Map }:
		return toDescribers(t.MapPlanModifiers())
	case interface{ ObjectPlanModifiers() []planmodifier.Object }:
		return toDescribers(t.ObjectPlanModifiers())
	case interface{ DynamicPlanModifiers() []planmodifier.Dynamic }:
		return toDescribers(t.DynamicPlanModifiers())
	}
	return nil
}

// describer is what every terraform-plugin-framework plan modifier
// implements, whatever the type of value it modifies.
type describer interface {
	Description(context.Context) string
}

// replacementKind reports whether the given plan modifiers make Terraform
// replace the resource: always for RequiresReplace, conditional for
// RequiresReplaceIf and RequiresReplaceIfConfigured, and "" otherwise.
func replacementKind(ctx context.Context, mods []describer) ImmutabilityKind {
	var kind ImmutabilityKind
	for _, m := range mods {
		if t := reflect.TypeOf(m); t == nil || t.Name() != frameworkRequiresReplaceIfType {
			continue
		}
		if m.Description(ctx) == frameworkRequiresReplaceDescription {
			return ImmutabilityAlways
		}
		kind = ImmutabilityConditional
	}
	return kind
}
