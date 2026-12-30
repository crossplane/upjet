// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"bytes"
	"os"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"sigs.k8s.io/yaml"

	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/registry"
	"github.com/crossplane/upjet/v2/pkg/types/conversion/tfjson"
)

func TestTransformFieldsSecretRefName(t *testing.T) {
	r := config.DefaultResource("test_resource", &schema.Resource{Schema: map[string]*schema.Schema{
		"admin_password": {Type: schema.TypeString, Required: true, Sensitive: true},
		"gcp_json_credentials": {
			Type:        schema.TypeString,
			Required:    true,
			Sensitive:   true,
			Description: "+upjet:crd:field:JSONTag=gcpJsonCredentialsSecretRef,omitempty",
		},
	}}, nil, nil)
	params := map[string]any{"admin_password": "secret", "gcp_json_credentials": "secret"}

	transformFields(r, params, nil, "", true, "")

	ref := map[string]any{"name": "example-secret", "key": "example-key"}
	want := map[string]any{"adminPasswordSecretRef": ref, "gcpJsonCredentialsSecretRef": ref}
	if diff := cmp.Diff(want, params); diff != "" {
		t.Errorf("transformFields(...): -want, +got:\n%s", diff)
	}
}

func TestFlattenSchemaTypeObjects(t *testing.T) {
	objectSchema := func(fields map[string]*schema.Schema) *schema.Schema {
		return &schema.Schema{
			Type:     tfjson.SchemaTypeObject,
			MaxItems: 1,
			Elem:     &schema.Resource{Schema: fields},
		}
	}
	r := config.DefaultResource("test_resource", &schema.Resource{Schema: map[string]*schema.Schema{
		"object_block": objectSchema(map[string]*schema.Schema{
			"inner_object": objectSchema(map[string]*schema.Schema{
				"value_field": {Type: schema.TypeString},
			}),
		}),
		"parent_list": {
			Type: schema.TypeList,
			Elem: &schema.Resource{Schema: map[string]*schema.Schema{
				"object_block": objectSchema(map[string]*schema.Schema{
					"value_field": {Type: schema.TypeString},
				}),
			}},
		},
	}}, nil, nil)

	tests := map[string]struct {
		params map[string]any
		want   map[string]any
	}{
		"NestedObjects": {
			params: map[string]any{
				"objectBlock": []any{map[string]any{
					"innerObject": []any{map[string]any{"valueField": "value"}},
				}},
			},
			want: map[string]any{
				"objectBlock": map[string]any{
					"innerObject": map[string]any{"valueField": "value"},
				},
			},
		},
		"ObjectInsideList": {
			params: map[string]any{
				"parentList": []any{
					map[string]any{"objectBlock": []any{map[string]any{"valueField": "one"}}},
					map[string]any{"objectBlock": []any{map[string]any{"valueField": "two"}}},
				},
			},
			want: map[string]any{
				"parentList": []any{
					map[string]any{"objectBlock": map[string]any{"valueField": "one"}},
					map[string]any{"objectBlock": map[string]any{"valueField": "two"}},
				},
			},
		},
		"AlreadyObject": {
			params: map[string]any{
				"objectBlock": map[string]any{
					"innerObject": map[string]any{"valueField": "value"},
				},
			},
			want: map[string]any{
				"objectBlock": map[string]any{
					"innerObject": map[string]any{"valueField": "value"},
				},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			flattenSchemaTypeObjects(tt.params, r.TerraformResource)
			if diff := cmp.Diff(tt.want, tt.params); diff != "" {
				t.Errorf("flattenSchemaTypeObjects(...): -want, +got:\n%s", diff)
			}
		})
	}
}

func TestStoreExamplesWithDependency(t *testing.T) {
	const big = int64(9007199254740993)
	const depJSON = `{"metadata":[{"uid":"test-uid"}]}`
	const ref = "${test_resource.example.metadata[0].uid}"
	r := config.DefaultResource("test_resource", &schema.Resource{Schema: map[string]*schema.Schema{
		"metadata": {
			Type: tfjson.SchemaTypeObject,
			Elem: &schema.Resource{Schema: map[string]*schema.Schema{
				"uid": {Type: schema.TypeString},
			}},
		},
	}}, nil, &registry.Resource{Examples: []registry.ResourceExample{{
		Name: "example", Manifest: depJSON,
		Paved: *fieldpath.Pave(map[string]any{"metadata": []any{map[string]any{"uid": "test-uid"}}}),
	}}})
	root := config.DefaultResource("test_root", &schema.Resource{}, nil, &registry.Resource{Examples: []registry.ResourceExample{{
		Name: "root", Manifest: `{"id":9007199254740993,"uid":"` + ref + `"}`,
		Paved:        *fieldpath.Pave(map[string]any{"id": big, "uid": ref}),
		Dependencies: registry.Dependencies{"test_resource.example": depJSON},
	}}})
	eg := NewGenerator(t.TempDir(), "", "", map[string]*config.Resource{root.Name: root, r.Name: r})
	for _, cfg := range []*config.Resource{root, r} {
		if err := eg.Generate("example.org", cfg.Version, cfg); err != nil {
			t.Fatal(err)
		}
	}
	if err := eg.StoreExamples(); err != nil {
		t.Fatal(err)
	}
	pm := eg.resources[r.Name+".*"]
	if _, err := pm.Paved.GetString("spec.forProvider.metadata[0].uid"); err != nil {
		t.Errorf("writeManifest(...) mutated the reference source shape: %v", err)
	}
	data, err := os.ReadFile(eg.resources[root.Name+".*"].ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	docs := bytes.Split(data, []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("got %d documents, want root and dependency", len(docs))
	}
	for i, doc := range docs {
		var manifest struct {
			Spec struct {
				ForProvider struct {
					ID       int64
					UID      string
					Metadata struct{ UID string }
				}
			}
		}
		if err := yaml.Unmarshal(doc, &manifest); err != nil {
			t.Fatal(err)
		}
		params := manifest.Spec.ForProvider
		if i == 0 && (params.ID != big || params.UID != "test-uid") {
			t.Errorf("root parameters: %+v", params)
		}
		if i == 1 && params.Metadata.UID != "test-uid" {
			t.Errorf("dependency parameters: %+v", params)
		}
	}
}
