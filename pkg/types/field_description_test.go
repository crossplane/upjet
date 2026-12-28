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
		"OtherSeparator":      {doc: "(string: <required>) - The multi-region key.", want: "The multi-region key."},
		"ColonSeparator":      {doc: ": - (Optional) The key.", want: "The key."},
		"RequiredQualified":   {doc: "(Required - AWS) Region of the bucket.", want: "Region of the bucket."},
		"TypeMarker":          {doc: "(String) Unique 24-hexadecimal digit string.", want: "Unique 24-hexadecimal digit string."},
		"CollectionMarker":    {doc: "(Set of String) Human-readable label.", want: "Human-readable label."},
		"NestedSchema":        {doc: "(Attributes List) The rules. (see below for nested schema)", want: "The rules."},
		"BlockMarker":         {doc: "(Block List, Max: 1) Per-node settings.", want: "Per-node settings."},
		"UnrelatedParenthese": {doc: "(Deprecated) Use node-pool instead.", want: "(Deprecated) Use node-pool instead."},
		"ProseParentheses":    {doc: "(Set members must be unique) Values.", want: "(Set members must be unique) Values."},
		"Modifiers":           {doc: "(Attributes Set, Min: 1, Max: 3) Rules.", want: "Rules."},
		"Deprecated":          {doc: "(String, Deprecated) The old name.", want: "Deprecated. The old name."},
		"DeprecatedNoText":    {doc: "(String, Deprecated)", want: "Deprecated."},
		"NestedCollection":    {doc: "(Map of List of String, Sensitive) Secrets.", want: "Secrets."},
		"WriteOnly":           {doc: "(String, Sensitive, Write-only) The password.", want: "The password."},
		"ReadOnlyBlock":       {doc: "(Block, Read-only) The status.", want: "The status."},
		"Tuple":               {doc: "(Tuple) The range.", want: "The range."},
		"ProseCollection":     {doc: "(Set of allowed values) The mode.", want: "(Set of allowed values) The mode."},
		"ProseBeforeDash":     {doc: "(Set members must be unique) - Values.", want: "(Set members must be unique) - Values."},
		"LowercaseProse":      {doc: "(string must be unique) - Values.", want: "(string must be unique) - Values."},
		"NoteBeforeDash":      {doc: "(Note: x) - Values.", want: "(Note: x) - Values."},
		"DeprecatedProseDash": {doc: "(Deprecated) - Use node-pool instead.", want: "(Deprecated) - Use node-pool instead."},
		"DeprecatedDash":      {doc: "(String, Deprecated) - The old name.", want: "Deprecated. The old name."},
		"DeprecatedInText":    {doc: "(String, Deprecated) Deprecated: use name.", want: "Deprecated: use name."},
		"DefaultValue":        {doc: "(int:0) - The per-node limit.", want: "The per-node limit."},
		"DefaultWithSpaces":   {doc: "(string: \"hello world\") - The label.", want: "The label."},
		"DefaultWithEscape":   {doc: "(string: \"say \\\"hi\\\"\") - The label.", want: "The label."},
		"GoSlice":             {doc: "([]string: <optional>) - The names.", want: "The names."},
		"GoMap":               {doc: "(map[string]string) - The labels.", want: "The labels."},
		"LowercaseCollection": {doc: "(list of strings) - The names.", want: "The names."},
		"LowercaseMaps":       {doc: "(list of maps) - The tasks.", want: "The tasks."},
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
		doc        string
		schemaDoc  string
		want       int
		deprecated bool
	}{
		"CopyOfSchemaDescription": {doc: "(String) Identifies your project, also known as groupId.", want: 1},
		"DeprecatedCopy":          {doc: "(String, Deprecated) Identifies your project, also known as groupId.", want: 1, deprecated: true},
		"DeprecatedDashCopy":      {doc: "(String, Deprecated) - Identifies your project, also known as groupId.", want: 1, deprecated: true},
		"DeprecatedInDescription": {doc: "(String, Deprecated) Deprecated. Use name.", schemaDoc: "Deprecated. Use name.", want: 1, deprecated: true},
		"DeprecatedOnlyInText":    {doc: "(String) Deprecated. Use name.", schemaDoc: "Deprecated. Use name.", want: 1, deprecated: true},
		"DifferentDoc":            {doc: "- (Required) The project that owns the key.", want: 1},
		"DifferentDeprecatedDoc":  {doc: "(String, Deprecated) The project that owns the key.", want: 1, deprecated: true},
		"MultilineSchema":         {doc: "(String) First line.", schemaDoc: "First line.\nSecond line.", want: 2},
		"CopyWithLineBreaks":      {doc: "(String) Identifies your project,\nalso known as groupId.", want: 1},
		"CopyOfNestedBlock":       {doc: "(Block List) Identifies your project, also known as groupId. (see below for nested schema)", want: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.schemaDoc == "" {
				tc.schemaDoc = description
			}
			cfg := &config.Resource{MetaResource: &registry.Resource{ArgumentDocs: map[string]string{"project_id": tc.doc}}}
			g := NewBuilder(types.NewPackage("example", "example"), CRDScopeCluster)
			f, err := NewField(g, cfg, &resource{}, &schema.Schema{Type: schema.TypeString, Description: tc.schemaDoc}, "project_id", nil, nil, []string{"Key"}, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(strings.Split(strings.TrimSpace(f.Comment.Text), "\n")); got != tc.want {
				t.Errorf("description lines: want %d, got %d: %q", tc.want, got, f.Comment.Text)
			}
			if got := strings.HasPrefix(strings.TrimSpace(f.Comment.Text), deprecatedPrefix); got != tc.deprecated {
				t.Errorf("deprecated: want %t, got %t: %q", tc.deprecated, got, f.Comment.Text)
			}
		})
	}
}

func TestNewFieldDescriptionSource(t *testing.T) {
	const glue = "The AWS region of the Glue schema registry."
	const kinesis = "The AWS region of the Kinesis stream."
	cases := map[string]struct {
		docs   map[string]string
		path   []string
		schema string
		want   string
	}{
		"OtherFieldWithSameName":   {docs: map[string]string{"region": "(String) " + glue}, path: []string{"kinesis"}, schema: kinesis, want: kinesis},
		"OtherFieldIsDeprecated":   {docs: map[string]string{"region": "(String, Deprecated) " + glue}, path: []string{"kinesis"}, schema: kinesis, want: kinesis},
		"ProseTakenAsExactMatch":   {docs: map[string]string{"region": ", size, tags"}, schema: kinesis, want: kinesis},
		"NoSchemaDescription":      {docs: map[string]string{"kinesis.region": "(String) " + kinesis}, path: []string{"kinesis", "*"}, want: kinesis},
		"FallbackWithoutSchemaDoc": {docs: map[string]string{"region": "(String) " + glue}, path: []string{"glue"}, want: glue},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Resource{MetaResource: &registry.Resource{ArgumentDocs: tc.docs}}
			g := NewBuilder(types.NewPackage("example", "example"), CRDScopeCluster)
			f, err := NewField(g, cfg, &resource{}, &schema.Schema{Type: schema.TypeString, Description: tc.schema}, "region", tc.path, nil, []string{"Key"}, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(f.Comment.Text); got != tc.want {
				t.Errorf("want %q, got %q", tc.want, got)
			}
		})
	}
}
