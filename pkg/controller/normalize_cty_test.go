// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

func blockSchema() map[string]*schema.Schema {
	return map[string]*schema.Schema{
		"block": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{
			Schema: map[string]*schema.Schema{"inner": {Type: schema.TypeString, Optional: true}},
		}},
	}
}

func TestNormalizeNullValues(t *testing.T) {
	blockObj := cty.Object(map[string]cty.Type{"inner": cty.String})
	cases := map[string]struct {
		schemaMap map[string]*schema.Schema
		val       cty.Value
		want      cty.Value
	}{
		"NullBlockBecomesEmptyList": {
			schemaMap: blockSchema(),
			val:       cty.ObjectVal(map[string]cty.Value{"block": cty.NullVal(cty.List(blockObj))}),
			want:      cty.ObjectVal(map[string]cty.Value{"block": cty.ListValEmpty(blockObj)}),
		},
		"NullNonBlockAttributeStaysNull": {
			schemaMap: map[string]*schema.Schema{
				"tags": {Type: schema.TypeList, Optional: true, Elem: &schema.Schema{Type: schema.TypeString}},
			},
			val:  cty.ObjectVal(map[string]cty.Value{"tags": cty.NullVal(cty.List(cty.String))}),
			want: cty.ObjectVal(map[string]cty.Value{"tags": cty.NullVal(cty.List(cty.String))}),
		},
		"NullPrimitiveStaysNull": {
			schemaMap: map[string]*schema.Schema{
				"name": {Type: schema.TypeString, Optional: true},
			},
			val:  cty.ObjectVal(map[string]cty.Value{"name": cty.NullVal(cty.String)}),
			want: cty.ObjectVal(map[string]cty.Value{"name": cty.NullVal(cty.String)}),
		},
		"NullBlockInsideListElementBecomesEmptyList": {
			schemaMap: map[string]*schema.Schema{
				"outer": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: blockSchema()}},
			},
			val: cty.ObjectVal(map[string]cty.Value{
				"outer": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
					"block": cty.NullVal(cty.List(blockObj)),
				})}),
			}),
			want: cty.ObjectVal(map[string]cty.Value{
				"outer": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
					"block": cty.ListValEmpty(blockObj),
				})}),
			}),
		},
		"MixedBlockPresenceInList": {
			schemaMap: map[string]*schema.Schema{
				"outer": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: blockSchema()}},
			},
			val: cty.ObjectVal(map[string]cty.Value{
				"outer": cty.ListVal([]cty.Value{
					cty.ObjectVal(map[string]cty.Value{"block": cty.NullVal(cty.List(blockObj))}),
					cty.ObjectVal(map[string]cty.Value{"block": cty.ListVal([]cty.Value{
						cty.ObjectVal(map[string]cty.Value{"inner": cty.StringVal("x")}),
					})}),
				}),
			}),
			want: cty.ObjectVal(map[string]cty.Value{
				"outer": cty.ListVal([]cty.Value{
					cty.ObjectVal(map[string]cty.Value{"block": cty.ListValEmpty(blockObj)}),
					cty.ObjectVal(map[string]cty.Value{"block": cty.ListVal([]cty.Value{
						cty.ObjectVal(map[string]cty.Value{"inner": cty.StringVal("x")}),
					})}),
				}),
			}),
		},
		"SchemalessAttributesArePreserved": {
			schemaMap: blockSchema(),
			val: cty.ObjectVal(map[string]cty.Value{
				"block":    cty.NullVal(cty.List(blockObj)),
				"id":       cty.StringVal("some-id"),
				"timeouts": cty.NullVal(cty.EmptyObject),
			}),
			want: cty.ObjectVal(map[string]cty.Value{
				"block":    cty.ListValEmpty(blockObj),
				"id":       cty.StringVal("some-id"),
				"timeouts": cty.NullVal(cty.EmptyObject),
			}),
		},
		"EmptyBlockListStaysAsIs": {
			schemaMap: blockSchema(),
			val:       cty.ObjectVal(map[string]cty.Value{"block": cty.ListValEmpty(blockObj)}),
			want:      cty.ObjectVal(map[string]cty.Value{"block": cty.ListValEmpty(blockObj)}),
		},
		"UnknownValuePassesThrough": {
			schemaMap: blockSchema(),
			val:       cty.UnknownVal(cty.Object(map[string]cty.Type{"block": cty.List(blockObj)})),
			want:      cty.UnknownVal(cty.Object(map[string]cty.Type{"block": cty.List(blockObj)})),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := normalizeNullValues(tc.val, tc.schemaMap)
			if !got.RawEquals(tc.want) {
				t.Errorf("want %#v, got %#v", tc.want, got)
			}
		})
	}
}
