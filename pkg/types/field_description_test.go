// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"go/types"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/registry"
)

func TestGetDescription(t *testing.T) {
	cases := map[string]struct{ doc, want string }{
		"ClassicOptional":     {doc: "- (Optional) Key-value map of tags.", want: "Key-value map of tags."},
		"ClassicNoMarker":     {doc: "- The volume ARN (e.g., vol-59fcb34e).", want: "The volume ARN (e.g., vol-59fcb34e)."},
		"NoDash":              {doc: "(Optional) A multi-region snapshot.", want: "A multi-region snapshot."},
		"MarkerBeforeDash":    {doc: "(Optional) - The name.", want: "The name."},
		"RequiredQualified":   {doc: "(Required - AWS) Region of the bucket.", want: "Region of the bucket."},
		"TypeMarker":          {doc: "(String) Unique 24-hexadecimal digit string.", want: "Unique 24-hexadecimal digit string."},
		"CollectionMarker":    {doc: "(Set of String) Human-readable label.", want: "Human-readable label."},
		"BlockMarker":         {doc: "(Block List, Max: 1) Per-node settings.", want: "Per-node settings."},
		"UnrelatedParenthese": {doc: "(Deprecated) Use node-pool instead.", want: "(Deprecated) Use node-pool instead."},
		"ProseParentheses":    {doc: "(Set members must be unique) Values.", want: "(Set members must be unique) Values."},
		"Modifiers":           {doc: "(Attributes Set, Min: 1, Max: 3) Rules.", want: "Rules."},
		"NestedCollection":    {doc: "(Map of List of String, Sensitive) Secrets.", want: "Secrets."},
		"Untrimmed":           {doc: "  - A cross-zone setting.", want: "A cross-zone setting."},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := getDescription(tc.doc); got != tc.want {
				t.Errorf("getDescription(%q): want %q, got %q", tc.doc, tc.want, got)
			}
		})
	}
}

func TestNewFieldDescriptionNotRepeated(t *testing.T) {
	description := "Identifies your project, also known as `groupId`."
	cases := map[string]struct {
		doc  string
		want int
	}{
		"CopyOfSchemaDescription": {doc: "(String) Identifies your project, also known as groupId.", want: 1},
		"DifferentDoc":            {doc: "- (Required) The project that owns the key.", want: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Resource{MetaResource: &registry.Resource{ArgumentDocs: map[string]string{"project_id": tc.doc}}}
			g := NewBuilder(types.NewPackage("example", "example"), CRDScopeCluster)
			f, err := NewField(g, cfg, &resource{}, &schema.Schema{Type: schema.TypeString, Description: description}, "project_id", nil, nil, []string{"Key"}, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(strings.Split(strings.TrimSpace(f.Comment.Text), "\n")); got != tc.want {
				t.Errorf("description lines: want %d, got %d: %q", tc.want, got, f.Comment.Text)
			}
		})
	}
}
