// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// normalizeNullValues returns a copy of val in which null nested blocks are
// replaced with empty values of the same cty type, mirroring Terraform core,
// which hands providers empty collections instead of nulls for unset blocks.
// Providers consuming the raw config are not required to be null-safe.
// Only attributes whose schema describes a nested block are normalized. All
// other values, e.g. the implicit id or timeouts attributes added by
// CoreConfigSchema, are copied through unchanged.
func normalizeNullValues(val cty.Value, schemaMap map[string]*schema.Schema) cty.Value {
	if !val.IsKnown() || val.IsNull() || !val.Type().IsObjectType() {
		return val
	}

	newAttrs := make(map[string]cty.Value, val.LengthInt())
	for it := val.ElementIterator(); it.Next(); {
		name, attrVal := it.Element()
		res, ok := blockResource(schemaMap[name.AsString()])
		if !ok {
			newAttrs[name.AsString()] = attrVal
			continue
		}
		newAttrs[name.AsString()] = normalizeBlockValue(attrVal, res)
	}
	return cty.ObjectVal(newAttrs)
}

// blockResource returns the element resource of sch if sch describes a nested
// block, i.e. has a *schema.Resource as its Elem.
func blockResource(sch *schema.Schema) (*schema.Resource, bool) {
	if sch == nil || sch.Elem == nil {
		return nil, false
	}
	res, ok := sch.Elem.(*schema.Resource)
	return res, ok
}

// normalizeBlockValue normalizes a nested block value: a null block becomes an
// empty value of the same cty type, and the elements of a known list, set, map
// or (single/group-nested) object block are normalized recursively while
// preserving the value's cty type.
func normalizeBlockValue(val cty.Value, res *schema.Resource) cty.Value { //nolint:gocyclo // one branch per cty kind is easier to follow as a unit
	if !val.IsKnown() {
		return val
	}
	if val.IsNull() {
		return emptyLike(val.Type())
	}

	switch {
	case val.Type().IsListType() || val.Type().IsSetType() || val.Type().IsTupleType():
		if val.LengthInt() == 0 {
			return val
		}
		elems := make([]cty.Value, 0, val.LengthInt())
		for it := val.ElementIterator(); it.Next(); {
			_, elemVal := it.Element()
			elems = append(elems, normalizeNullValues(elemVal, res.Schema))
		}
		switch {
		case val.Type().IsListType():
			return cty.ListVal(elems)
		case val.Type().IsSetType():
			return cty.SetVal(elems)
		default:
			return cty.TupleVal(elems)
		}
	case val.Type().IsMapType():
		if val.LengthInt() == 0 {
			return val
		}
		newVals := make(map[string]cty.Value, val.LengthInt())
		for it := val.ElementIterator(); it.Next(); {
			key, elemVal := it.Element()
			newVals[key.AsString()] = normalizeNullValues(elemVal, res.Schema)
		}
		return cty.MapVal(newVals)
	case val.Type().IsObjectType():
		// single- and group-nested blocks
		return normalizeNullValues(val, res.Schema)
	default:
		return val
	}
}

// emptyLike returns a non-null, empty cty.Value of type t: an empty list, set
// or map for collection types, and an object with all attributes null for
// object types. Types that cannot be emptied, e.g. primitives, stay null.
func emptyLike(t cty.Type) cty.Value {
	switch {
	case t.IsListType():
		return cty.ListValEmpty(t.ElementType())
	case t.IsSetType():
		return cty.SetValEmpty(t.ElementType())
	case t.IsMapType():
		return cty.MapValEmpty(t.ElementType())
	case t.IsObjectType():
		at := t.AttributeTypes()
		if len(at) == 0 {
			return cty.EmptyObjectVal
		}
		attrs := make(map[string]cty.Value, len(at))
		for name, attrType := range at {
			attrs[name] = cty.NullVal(attrType)
		}
		return cty.ObjectVal(attrs)
	default:
		return cty.NullVal(t)
	}
}
