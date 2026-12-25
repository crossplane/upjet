// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package traverser

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

func TestForceNewSync(t *testing.T) {
	src := TFResourceSchema{
		"test_resource": {
			Schema: map[string]*schema.Schema{
				"name": {Type: schema.TypeString, Required: true, ForceNew: true},
				"tags": {Type: schema.TypeMap, Optional: true},
				"vpc_config": {
					Type:     schema.TypeList,
					Required: true,
					Elem: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"subnet_ids": {Type: schema.TypeSet, Required: true, ForceNew: true, Elem: &schema.Schema{Type: schema.TypeString}},
						},
					},
				},
			},
		},
		"only_in_go_schema": {
			Schema: map[string]*schema.Schema{
				"name": {Type: schema.TypeString, Required: true, ForceNew: true},
			},
		},
	}
	target := TFResourceSchema{
		"test_resource": {
			Schema: map[string]*schema.Schema{
				"name": {Type: schema.TypeString, Required: true},
				"tags": {Type: schema.TypeMap, Optional: true},
				"vpc_config": {
					Type:     schema.TypeList,
					Required: true,
					Elem: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"subnet_ids": {Type: schema.TypeSet, Required: true, Elem: &schema.Schema{Type: schema.TypeString}},
						},
					},
				},
			},
		},
	}
	if err := src.Traverse(NewForceNewSync(target)); err != nil {
		t.Fatalf("Traverse(NewForceNewSync(...)): unexpected error: %v", err)
	}
	got := map[string]bool{
		"name":                  target["test_resource"].Schema["name"].ForceNew,
		"tags":                  target["test_resource"].Schema["tags"].ForceNew,
		"vpc_config":            target["test_resource"].Schema["vpc_config"].ForceNew,
		"vpc_config.subnet_ids": target["test_resource"].Schema["vpc_config"].Elem.(*schema.Resource).Schema["subnet_ids"].ForceNew,
	}
	want := map[string]bool{
		"name":                  true,
		"tags":                  false,
		"vpc_config":            false,
		"vpc_config.subnet_ids": true,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("ForceNew in the target schema: -want, +got:\n%s", diff)
	}
}
