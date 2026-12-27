// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/crossplane/upjet/v2/pkg/config"
	conversiontfjson "github.com/crossplane/upjet/v2/pkg/types/conversion/tfjson"
)

func TestBuilder_generateTypeName(t *testing.T) {
	type args struct {
		existing []string
		suffix   string
		names    []string

		overrideFieldNames map[string]string
	}
	type want struct {
		out string
		err error
	}
	cases := map[string]struct {
		args
		want
	}{
		"NoExisting": {
			args: args{
				existing: []string{
					"SomeOtherType",
				},
				suffix: "Parameters",
				names: []string{
					"Subnetwork",
				},
			},
			want: want{
				out: "SubnetworkParameters",
				err: nil,
			},
		},
		"NoExistingMultipleIndexes": {
			args: args{
				existing: []string{
					"SomeOtherType",
				},
				suffix: "Parameters",
				names: []string{
					"RouterNat",
					"Subnetwork",
				},
			},
			want: want{
				out: "SubnetworkParameters",
				err: nil,
			},
		},
		"NoIndexExists": {
			args: args{
				existing: []string{
					"SubnetworkParameters",
				},
				suffix: "Parameters",
				names: []string{
					"Subnetwork",
				},
			},
			want: want{
				out: "SubnetworkParameters_2",
				err: nil,
			},
		},
		"MultipleIndexesExist": {
			args: args{
				existing: []string{
					"SubnetworkParameters",
					"SubnetworkParameters_2",
					"SubnetworkParameters_3",
					"SubnetworkParameters_4",
				},
				suffix: "Parameters",
				names: []string{
					"Subnetwork",
				},
			},
			want: want{
				out: "SubnetworkParameters_5",
				err: nil,
			},
		},
		"ErrIfAllIndexesExist": {
			args: args{
				existing: []string{
					"SubnetworkParameters",
					"SubnetworkParameters_2",
					"SubnetworkParameters_3",
					"SubnetworkParameters_4",
					"SubnetworkParameters_5",
					"SubnetworkParameters_6",
					"SubnetworkParameters_7",
					"SubnetworkParameters_8",
					"SubnetworkParameters_9",
				},
				suffix: "Parameters",
				names: []string{
					"Subnetwork",
				},
			},
			want: want{
				err: errors.Errorf("could not generate a unique name for %s", "SubnetworkParameters"),
			},
		},
		"MultipleNamesPrependsBeforeIndexing": {
			args: args{
				existing: []string{
					"SubnetworkParameters",
				},
				suffix: "Parameters",
				names: []string{
					"RouterNat",
					"Subnetwork",
				},
			},
			want: want{
				out: "RouterNatSubnetworkParameters",
				err: nil,
			},
		},
		"MultipleNamesUsesIndexingIfNeeded": {
			args: args{
				existing: []string{
					"SubnetworkParameters",
					"RouterNatSubnetworkParameters",
				},
				suffix: "Parameters",
				names: []string{
					"RouterNat",
					"Subnetwork",
				},
			},
			want: want{
				out: "RouterNatSubnetworkParameters_2",
				err: nil,
			},
		},
		"AnySuffixWouldWorkSame": {
			args: args{
				existing: []string{
					"SubnetworkObservation",
					"SubnetworkObservation_2",
					"SubnetworkObservation_3",
					"SubnetworkObservation_4",
				},
				suffix: "Observation",
				names: []string{
					"Subnetwork",
				},
			},
			want: want{
				out: "SubnetworkObservation_5",
				err: nil,
			},
		},
		"OverrideFieldNames": {
			args: args{
				suffix: "Parameters",
				names: []string{
					"Cluster",
					"Tag",
				},
				overrideFieldNames: map[string]string{
					"TagParameters": "ClusterTagParameters",
				},
			},
			want: want{
				out: "ClusterTagParameters",
				err: nil,
			},
		},
	}
	for n, tc := range cases {
		t.Run(n, func(t *testing.T) {
			p := types.NewPackage("path/to/test", "test")
			for _, s := range tc.existing {
				p.Scope().Insert(types.NewTypeName(token.NoPos, p, s, &types.Struct{}))
			}

			g := &Builder{
				Package: p,
			}
			got, gotErr := generateTypeName(tc.args.suffix, g.Package, tc.args.overrideFieldNames, tc.args.names...)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("generateTypeName(...): -want error, +got error: %s", diff)
			}
			if diff := cmp.Diff(tc.want.out, got); diff != "" {
				t.Errorf("generateTypeName(...) out = %v, want %v", got, tc.want.out)
			}
		})
	}
}

func TestInjectServerSideApplyListMergeKeys(t *testing.T) {
	type want struct {
		description string
		err         error
	}
	cases := map[string]struct {
		cfg  *config.Resource
		want want
	}{
		"DefaultDescription": {
			cfg: &config.Resource{
				TerraformResource: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"rule": {
							Type: schema.TypeList,
							Elem: &schema.Resource{
								Schema: map[string]*schema.Schema{
									"name": {Type: schema.TypeString},
								},
							},
						},
					},
				},
				ServerSideApplyMergeStrategies: map[string]config.MergeStrategy{
					"rule": {
						ListMergeStrategy: config.ListMergeStrategy{
							MergeStrategy: config.ListTypeMap,
							ListMapKeys: config.ListMapKeys{
								InjectedKey: config.InjectedKey{
									Key: "index",
								},
							},
						},
					},
				},
			},
			want: want{
				description: descriptionInjectedKey,
			},
		},
		"CustomDescription": {
			cfg: &config.Resource{
				TerraformResource: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"rule": {
							Type: schema.TypeList,
							Elem: &schema.Resource{
								Schema: map[string]*schema.Schema{
									"name": {Type: schema.TypeString},
								},
							},
						},
					},
				},
				ServerSideApplyMergeStrategies: map[string]config.MergeStrategy{
					"rule": {
						ListMergeStrategy: config.ListMergeStrategy{
							MergeStrategy: config.ListTypeMap,
							ListMapKeys: config.ListMapKeys{
								InjectedKey: config.InjectedKey{
									Key:         "index",
									Description: "Custom description for the injected key.",
								},
							},
						},
					},
				},
			},
			want: want{
				description: "Custom description for the injected key.",
			},
		},
	}
	for n, tc := range cases {
		t.Run(n, func(t *testing.T) {
			err := injectServerSideApplyListMergeKeys(tc.cfg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Fatalf("injectServerSideApplyListMergeKeys(...): -want error, +got error: %s", diff)
			}
			if err != nil {
				return
			}
			el := tc.cfg.TerraformResource.Schema["rule"].Elem.(*schema.Resource)
			got := el.Schema["index"].Description
			if diff := cmp.Diff(tc.want.description, got); diff != "" {
				t.Errorf("injectServerSideApplyListMergeKeys(...) description: -want, +got: %s", diff)
			}
		})
	}
}

func TestBuild(t *testing.T) {
	type args struct {
		crdScope  CRDScope
		cfg       *config.Resource
		setupFunc func(*config.Resource)
	}
	type want struct {
		forProvider     string
		atProvider      string
		validationRules string
		err             error
		commentChecks   map[string]func(t *testing.T, comments map[string]string)
		typeChecks      map[string]func(t *testing.T, g Generated)
	}
	cases := map[string]struct {
		args
		want
	}{
		"Base_Types": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"id": {
								Type:     schema.TypeInt,
								Required: true,
							},
							"enable": {
								Type:     schema.TypeBool,
								Optional: true,
								Computed: true,
							},
							"value": {
								Type:     schema.TypeFloat,
								Optional: false,
								Computed: true,
							},
							"config": {
								Type:     schema.TypeString,
								Optional: false,
								Computed: true,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Enable *bool "json:\"enable,omitempty\" tf:\"enable,omitempty\""; ID *int64 "json:\"id,omitempty\" tf:\"id,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Config *string "json:\"config,omitempty\" tf:\"config,omitempty\""; Enable *bool "json:\"enable,omitempty\" tf:\"enable,omitempty\""; ID *int64 "json:\"id,omitempty\" tf:\"id,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Value *float64 "json:\"value,omitempty\" tf:\"value,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.id) || (has(self.initProvider) && has(self.initProvider.id))",message="spec.forProvider.id is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"Resource_Types": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"list": {
								Type:     schema.TypeList,
								Required: true,
								Elem: &schema.Schema{
									Type:     schema.TypeString,
									Required: true,
								},
							},
							"resource_in": {
								Type:     schema.TypeMap,
								Required: true,
								Elem:     &schema.Resource{},
							},
							"resource_out": {
								Type:     schema.TypeMap,
								Optional: false,
								Computed: true,
								Elem:     &schema.Resource{},
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{List []*string "json:\"list,omitempty\" tf:\"list,omitempty\""; ResourceIn map[string]example.ResourceInParameters "json:\"resourceIn,omitempty\" tf:\"resource_in,omitempty\""}`,
				atProvider:  `type example.Observation struct{List []*string "json:\"list,omitempty\" tf:\"list,omitempty\""; ResourceIn map[string]example.ResourceInParameters "json:\"resourceIn,omitempty\" tf:\"resource_in,omitempty\""; ResourceOut map[string]example.ResourceOutObservation "json:\"resourceOut,omitempty\" tf:\"resource_out,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.list) || (has(self.initProvider) && has(self.initProvider.list))",message="spec.forProvider.list is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.resourceIn) || (has(self.initProvider) && has(self.initProvider.resourceIn))",message="spec.forProvider.resourceIn is a required parameter"`,
			},
		},
		"Sensitive_Fields": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"key_1": {
								Type:      schema.TypeString,
								Optional:  true,
								Sensitive: true,
							},
							"key_2": {
								Type:      schema.TypeString,
								Sensitive: true,
							},
							"key_3": {
								Type:      schema.TypeList,
								Sensitive: true,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Key1SecretRef *github.com/crossplane/crossplane/apis/v2/core/v2.SecretKeySelector "json:\"key1SecretRef,omitempty\" tf:\"-\""; Key2SecretRef github.com/crossplane/crossplane/apis/v2/core/v2.SecretKeySelector "json:\"key2SecretRef\" tf:\"-\""; Key3SecretRef []github.com/crossplane/crossplane/apis/v2/core/v2.SecretKeySelector "json:\"key3SecretRef\" tf:\"-\""}`,
				atProvider:  `type example.Observation struct{}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.key2SecretRef)",message="spec.forProvider.key2SecretRef is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.key3SecretRef)",message="spec.forProvider.key3SecretRef is a required parameter"`,
			},
		},
		"Invalid_Sensitive_Fields": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"key_1": {
								Type:      schema.TypeFloat,
								Sensitive: true,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "*float64", "Key1"), `cannot build the Types for resource "test_resource"`),
			},
		},
		"Invalid_Sensitive_Observation_Map_of_Map": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeMap,
								Computed:  true,
								Sensitive: true,
								Elem:      schema.TypeMap,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "map[string]map[string]string", "Methods"), `cannot build the Types for resource "test_resource"`),
			},
		},
		"Valid_Sensitive_Observation_List_of_Map": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeList,
								Computed:  true,
								Sensitive: true,
								Elem:      schema.TypeMap,
							},
						},
					},
				},
			},
			want: want{forProvider: "type example.Parameters struct{}", atProvider: "type example.Observation struct{}"},
		},
		// A map field gets no wildcard, so extraction is handed the whole map and
		// its values have to be strings: list values are one level too deep.
		"Invalid_Sensitive_Observation_Map_of_List": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeMap,
								Computed:  true,
								Sensitive: true,
								Elem:      schema.TypeList,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "map[string][]string", "Methods"), `cannot build the Types for resource "test_resource"`),
			},
		},
		// A map of objects does get a wildcard, so extraction is handed one object
		// at a time and reads its string fields, like a list of objects. Rejecting
		// it would block a schema that has always generated.
		"Valid_Sensitive_Observation_Map_of_Object": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeMap,
								Computed:  true,
								Sensitive: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"token": {
											Type:      schema.TypeString,
											Computed:  true,
											Sensitive: true,
										},
									},
								},
							},
						},
					},
				},
			},
			want: want{forProvider: "type example.Parameters struct{}", atProvider: "type example.Observation struct{}"},
		},
		// A scalar that is not a string can never be extracted into the secret.
		"Invalid_Sensitive_Observation_Bool": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeBool,
								Computed:  true,
								Sensitive: true,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "*bool", "Methods"), `cannot build the Types for resource "test_resource"`),
			},
		},
		// The embedded singleton list keeps the wildcard but generates a pointer
		// to the object, so extraction is handed one object at a time.
		"Valid_Sensitive_Observation_Embedded_Singleton": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					SchemaElementOptions: config.SchemaElementOptions{
						"methods": {EmbeddedObject: true},
					},
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeList,
								Computed:  true,
								Sensitive: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"token": {
											Type:      schema.TypeString,
											Computed:  true,
											Sensitive: true,
										},
									},
								},
							},
						},
					},
				},
			},
			want: want{forProvider: "type example.Parameters struct{}", atProvider: "type example.Observation struct{}"},
		},
		// A SchemaTypeObject generates a pointer to the object with no wildcard,
		// so extraction is handed the whole object and reads its fields.
		"Valid_Sensitive_Observation_TypeObject": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      conversiontfjson.SchemaTypeObject,
								Computed:  true,
								Sensitive: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"token": {
											Type:      schema.TypeString,
											Computed:  true,
											Sensitive: true,
										},
									},
								},
							},
						},
					},
				},
			},
			want: want{forProvider: "type example.Parameters struct{}", atProvider: "type example.Observation struct{}"},
		},
		// Extraction writes one secret key per field of the object it is handed,
		// so an object field that is not a string cannot be extracted.
		"Invalid_Sensitive_Observation_Object_with_Bool_Field": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeList,
								Computed:  true,
								Sensitive: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"enabled": {
											Type:     schema.TypeBool,
											Computed: true,
										},
									},
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "[]example.MethodsObservation", "Methods"), `cannot build the Types for resource "test_resource"`),
			},
		},
		// A child dropped from the generated struct because it is sensitive is
		// still in the state, where parent extraction hands it to the string
		// read and fails on the list.
		"Invalid_Sensitive_Observation_Object_with_Sensitive_List_Child": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeList,
								Computed:  true,
								Sensitive: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"secrets": {
											Type:      schema.TypeList,
											Computed:  true,
											Sensitive: true,
											Elem:      schema.TypeString,
										},
									},
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "[]example.MethodsObservation", "Methods"), `cannot build the Types for resource "test_resource"`),
			},
		},
		// A TypeString child carries a string in the state whatever type is
		// generated for it, so a StringOrBool override does not make the
		// sensitive observation unextractable.
		"Valid_Sensitive_Observation_Object_with_Overridden_String_Field": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: config.DefaultResource("test_resource", &schema.Resource{
					Schema: map[string]*schema.Schema{
						"methods": {
							Type:      schema.TypeList,
							Computed:  true,
							Sensitive: true,
							Elem: &schema.Resource{
								Schema: map[string]*schema.Schema{
									"token": {
										Type:     schema.TypeString,
										Computed: true,
									},
								},
							},
						},
					},
				}, nil, nil),
				setupFunc: func(r *config.Resource) {
					r.Kind = ""
					if err := r.OverrideScalarFieldType("methods.token", NewStringOrBoolType()); err != nil {
						t.Fatalf("cannot override methods.token: %v", err)
					}
				},
			},
			want: want{forProvider: "type example.Parameters struct{}", atProvider: "type example.Observation struct{}"},
		},
		// AddSingletonListConversion on a map path generates a pointer to the
		// element type with no wildcard, but extraction is still handed the
		// whole map, whose list values fail the string read.
		"Invalid_Sensitive_Observation_Embedded_Map_of_Lists": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					SchemaElementOptions: config.SchemaElementOptions{
						"methods": {EmbeddedObject: true},
					},
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"methods": {
								Type:      schema.TypeMap,
								Computed:  true,
								Sensitive: true,
								Elem: &schema.Schema{
									Type: schema.TypeList,
									Elem: schema.TypeString,
								},
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "*[]string", "Methods"), `cannot build the Types for resource "test_resource"`),
			},
		},
		"References": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"reference_id": {
								Type:     schema.TypeString,
								Required: true,
							},
						},
					},
					References: map[string]config.Reference{
						"reference_id": {
							Type:         "string",
							RefFieldName: "ExternalResourceID",
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; ReferenceID *string "json:\"referenceId,omitempty\" tf:\"reference_id,omitempty\""; ExternalResourceID *github.com/crossplane/crossplane/apis/v2/core/v2.Reference "json:\"externalResourceId,omitempty\" tf:\"-\""; ReferenceIDSelector *github.com/crossplane/crossplane/apis/v2/core/v2.Selector "json:\"referenceIdSelector,omitempty\" tf:\"-\""}`,
				atProvider:  `type example.Observation struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; ReferenceID *string "json:\"referenceId,omitempty\" tf:\"reference_id,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"Invalid_Schema_Type": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeInvalid,
								Required: true,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(errors.Wrapf(errors.Errorf("invalid schema type %s", "TypeInvalid"), "cannot infer type from schema of field %s", "name"), `cannot build the Types for resource "test_resource"`),
			},
		},
		"Validation_Rules_With_Keywords": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							// "namespace" is a cel reserved value and should be wrapped when used in
							// validation rules (i.e., __namespace__)
							"namespace": {
								Type:     schema.TypeString,
								Required: true,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Namespace *string "json:\"namespace,omitempty\" tf:\"namespace,omitempty\""}`,
				atProvider:  `type example.Observation struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Namespace *string "json:\"namespace,omitempty\" tf:\"namespace,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.__namespace__) || (has(self.initProvider) && has(self.initProvider.__namespace__))",message="spec.forProvider.namespace is a required parameter"`,
			},
		},
		// namespaced CRD generation tests
		"Base_Types_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"id": {
								Type:     schema.TypeInt,
								Required: true,
							},
							"enable": {
								Type:     schema.TypeBool,
								Optional: true,
								Computed: true,
							},
							"value": {
								Type:     schema.TypeFloat,
								Optional: false,
								Computed: true,
							},
							"config": {
								Type:     schema.TypeString,
								Optional: false,
								Computed: true,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Enable *bool "json:\"enable,omitempty\" tf:\"enable,omitempty\""; ID *int64 "json:\"id,omitempty\" tf:\"id,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Config *string "json:\"config,omitempty\" tf:\"config,omitempty\""; Enable *bool "json:\"enable,omitempty\" tf:\"enable,omitempty\""; ID *int64 "json:\"id,omitempty\" tf:\"id,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Value *float64 "json:\"value,omitempty\" tf:\"value,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.id) || (has(self.initProvider) && has(self.initProvider.id))",message="spec.forProvider.id is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"Resource_Types_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"list": {
								Type:     schema.TypeList,
								Required: true,
								Elem: &schema.Schema{
									Type:     schema.TypeString,
									Required: true,
								},
							},
							"resource_in": {
								Type:     schema.TypeMap,
								Required: true,
								Elem:     &schema.Resource{},
							},
							"resource_out": {
								Type:     schema.TypeMap,
								Optional: false,
								Computed: true,
								Elem:     &schema.Resource{},
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{List []*string "json:\"list,omitempty\" tf:\"list,omitempty\""; ResourceIn map[string]example.ResourceInParameters "json:\"resourceIn,omitempty\" tf:\"resource_in,omitempty\""}`,
				atProvider:  `type example.Observation struct{List []*string "json:\"list,omitempty\" tf:\"list,omitempty\""; ResourceIn map[string]example.ResourceInParameters "json:\"resourceIn,omitempty\" tf:\"resource_in,omitempty\""; ResourceOut map[string]example.ResourceOutObservation "json:\"resourceOut,omitempty\" tf:\"resource_out,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.list) || (has(self.initProvider) && has(self.initProvider.list))",message="spec.forProvider.list is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.resourceIn) || (has(self.initProvider) && has(self.initProvider.resourceIn))",message="spec.forProvider.resourceIn is a required parameter"`,
			},
		},
		"Sensitive_Fields_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"key_1": {
								Type:      schema.TypeString,
								Optional:  true,
								Sensitive: true,
							},
							"key_2": {
								Type:      schema.TypeString,
								Sensitive: true,
							},
							"key_3": {
								Type:      schema.TypeList,
								Sensitive: true,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Key1SecretRef *github.com/crossplane/crossplane/apis/v2/core/v2.LocalSecretKeySelector "json:\"key1SecretRef,omitempty\" tf:\"-\""; Key2SecretRef github.com/crossplane/crossplane/apis/v2/core/v2.LocalSecretKeySelector "json:\"key2SecretRef\" tf:\"-\""; Key3SecretRef []github.com/crossplane/crossplane/apis/v2/core/v2.LocalSecretKeySelector "json:\"key3SecretRef\" tf:\"-\""}`,
				atProvider:  `type example.Observation struct{}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.key2SecretRef)",message="spec.forProvider.key2SecretRef is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.key3SecretRef)",message="spec.forProvider.key3SecretRef is a required parameter"`,
			},
		},
		"Invalid_Sensitive_Fields_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"key_1": {
								Type:      schema.TypeFloat,
								Sensitive: true,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(fmt.Errorf(`got type %q for field %q, only types "string", "*string", []string, []*string, "map[string]string" and "map[string]*string" supported as sensitive`, "*float64", "Key1"), `cannot build the Types for resource "test_resource"`),
			},
		},
		"References_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"reference_id": {
								Type:     schema.TypeString,
								Required: true,
							},
						},
					},
					References: map[string]config.Reference{
						"reference_id": {
							Type:         "string",
							RefFieldName: "ExternalResourceID",
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; ReferenceID *string "json:\"referenceId,omitempty\" tf:\"reference_id,omitempty\""; ExternalResourceID *github.com/crossplane/crossplane/apis/v2/core/v2.NamespacedReference "json:\"externalResourceId,omitempty\" tf:\"-\""; ReferenceIDSelector *github.com/crossplane/crossplane/apis/v2/core/v2.NamespacedSelector "json:\"referenceIdSelector,omitempty\" tf:\"-\""}`,
				atProvider:  `type example.Observation struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; ReferenceID *string "json:\"referenceId,omitempty\" tf:\"reference_id,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"Invalid_Schema_Type_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					Name: "test_resource",
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeInvalid,
								Required: true,
							},
						},
					},
				},
			},
			want: want{
				err: errors.Wrapf(errors.Wrapf(errors.Errorf("invalid schema type %s", "TypeInvalid"), "cannot infer type from schema of field %s", "name"), `cannot build the Types for resource "test_resource"`),
			},
		},
		"Validation_Rules_With_Keywords_namespaced": {
			args: args{
				crdScope: CRDScopeNamespaced,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							// "namespace" is a cel reserved value and should be wrapped when used in
							// validation rules (i.e., __namespace__)
							"namespace": {
								Type:     schema.TypeString,
								Required: true,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Namespace *string "json:\"namespace,omitempty\" tf:\"namespace,omitempty\""}`,
				atProvider:  `type example.Observation struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Namespace *string "json:\"namespace,omitempty\" tf:\"namespace,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.__namespace__) || (has(self.initProvider) && has(self.initProvider.__namespace__))",message="spec.forProvider.namespace is a required parameter"`,
			},
		},
		"Map_of_Map": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"metadata": {
								Type:     schema.TypeMap,
								Required: true,
								Elem:     schema.TypeMap,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Metadata map[string]map[string]string "json:\"metadata,omitempty\" tf:\"metadata,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Metadata map[string]map[string]string "json:\"metadata,omitempty\" tf:\"metadata,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.metadata) || (has(self.initProvider) && has(self.initProvider.metadata))",message="spec.forProvider.metadata is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"List_of_Map": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"methods": {
								Type:     schema.TypeList,
								Required: true,
								Elem:     schema.TypeMap,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Methods []map[string]string "json:\"methods,omitempty\" tf:\"methods,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Methods []map[string]string "json:\"methods,omitempty\" tf:\"methods,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.methods) || (has(self.initProvider) && has(self.initProvider.methods))",message="spec.forProvider.methods is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"Set_of_Map": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"methods": {
								Type:     schema.TypeSet,
								Required: true,
								Elem:     schema.TypeMap,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Methods []map[string]string "json:\"methods,omitempty\" tf:\"methods,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Methods []map[string]string "json:\"methods,omitempty\" tf:\"methods,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.methods) || (has(self.initProvider) && has(self.initProvider.methods))",message="spec.forProvider.methods is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"List_of_Map_in_Resource": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"verification": {
								Type:     schema.TypeList,
								Required: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"methods": {
											Type:     schema.TypeList,
											Optional: false,
											Computed: true,
											Elem:     schema.TypeMap,
										},
										"status": {
											Type:     schema.TypeString,
											Optional: false,
											Computed: true,
										},
									},
								},
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Verification []example.VerificationParameters "json:\"verification,omitempty\" tf:\"verification,omitempty\""}`,
				atProvider:  `type example.Observation struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; Verification []example.VerificationObservation "json:\"verification,omitempty\" tf:\"verification,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.verification) || (has(self.initProvider) && has(self.initProvider.verification))",message="spec.forProvider.verification is a required parameter"`,
				typeChecks: map[string]func(t *testing.T, g Generated){
					"ObservationElemMethods": func(t *testing.T, g Generated) {
						ver := structAt(t, g.AtProviderType, "Verification")
						if got := fieldOf(t, ver, "Methods").Type().String(); got != "[]map[string]string" {
							t.Errorf("VerificationObservation.Methods: want []map[string]string, got %s", got)
						}
					},
				},
			},
		},
		"TypeMap_with_TypeList_Elem": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"data": {
								Type:     schema.TypeMap,
								Required: true,
								Elem:     schema.TypeList,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Data map[string][]string "json:\"data,omitempty\" tf:\"data,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Data map[string][]string "json:\"data,omitempty\" tf:\"data,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.data) || (has(self.initProvider) && has(self.initProvider.data))",message="spec.forProvider.data is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"TypeMap_with_TypeSet_Elem": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"data": {
								Type:     schema.TypeMap,
								Required: true,
								Elem:     schema.TypeSet,
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Data map[string][]string "json:\"data,omitempty\" tf:\"data,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				atProvider:  `type example.Observation struct{Data map[string][]string "json:\"data,omitempty\" tf:\"data,omitempty\""; Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""}`,
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.data) || (has(self.initProvider) && has(self.initProvider.data))",message="spec.forProvider.data is a required parameter"
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		// When a field is both marked as required (via MarkAsRequired) and has a
		// reference configured, NewReferenceField resets f.Required to false because
		// the field is satisfiable via *Ref/*Selector. No XValidation should be emitted.
		"Required_Field_With_Reference_Omits_XValidation": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"name": {
								Type:     schema.TypeString,
								Required: true,
							},
							"subnet_id": {
								Type:     schema.TypeString,
								Required: true,
							},
						},
					},
					References: map[string]config.Reference{
						"subnet_id": {
							TerraformName: "aws_subnet",
						},
					},
				},
				setupFunc: func(r *config.Resource) {
					r.MarkAsRequired("subnet_id")
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; SubnetID *string "json:\"subnetId,omitempty\" tf:\"subnet_id,omitempty\""; SubnetIDRef *github.com/crossplane/crossplane/apis/v2/core/v2.Reference "json:\"subnetIdRef,omitempty\" tf:\"-\""; SubnetIDSelector *github.com/crossplane/crossplane/apis/v2/core/v2.Selector "json:\"subnetIdSelector,omitempty\" tf:\"-\""}`,
				atProvider:  `type example.Observation struct{Name *string "json:\"name,omitempty\" tf:\"name,omitempty\""; SubnetID *string "json:\"subnetId,omitempty\" tf:\"subnet_id,omitempty\""}`,
				// Only "name" should have an XValidation; "subnet_id" is satisfiable via SubnetIDRef/SubnetIDSelector.
				validationRules: `
// +kubebuilder:validation:XValidation:rule="!('*' in self.managementPolicies || 'Create' in self.managementPolicies || 'Update' in self.managementPolicies) || has(self.forProvider.name) || (has(self.initProvider) && has(self.initProvider.name))",message="spec.forProvider.name is a required parameter"`,
			},
		},
		"SSA_InjectedKey_Not_In_Observation_Comments": {
			args: args{
				crdScope: CRDScopeCluster,
				cfg: &config.Resource{
					TerraformResource: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"rule": {
								Type:     schema.TypeList,
								Optional: true,
								Elem: &schema.Resource{
									Schema: map[string]*schema.Schema{
										"name": {
											Type:     schema.TypeString,
											Required: true,
										},
										"action": {
											Type:     schema.TypeString,
											Required: true},
									},
								},
							},
						},
					},
					ServerSideApplyMergeStrategies: config.ServerSideApplyMergeStrategies{
						"rule": {
							ListMergeStrategy: config.ListMergeStrategy{
								MergeStrategy: config.ListTypeMap,
								ListMapKeys: config.ListMapKeys{
									InjectedKey: config.InjectedKey{
										Key:          "ruleIndex",
										DefaultValue: "0",
									},
								},
							},
						},
					},
				},
			},
			want: want{
				forProvider: `type example.Parameters struct{Rule []example.RuleParameters "json:\"rule,omitempty\" tf:\"rule,omitempty\""}`,
				atProvider:  `type example.Observation struct{Rule []example.RuleObservation "json:\"rule,omitempty\" tf:\"rule,omitempty\""}`,
				commentChecks: map[string]func(t *testing.T, comments map[string]string){
					"ParametersRuleHasSSAMarkers": func(t *testing.T, comments map[string]string) {
						t.Helper()
						v := comments["example.Parameters:Rule"]
						if !strings.Contains(v, "+listType=map") {
							t.Errorf("Parameters Rule comment missing +listType=map: %s", v)
						}
						if !strings.Contains(v, "+listMapKey=ruleIndex") {
							t.Errorf("Parameters Rule comment missing +listMapKey=ruleIndex: %s", v)
						}
					},
					"ObservationRuleNoSSAMarkers": func(t *testing.T, comments map[string]string) {
						t.Helper()
						v := comments["example.Observation:Rule"]
						if strings.Contains(v, "+listType=map") {
							t.Errorf("Observation Rule comment must not contain +listType=map: %s", v)
						}
						if strings.Contains(v, "+listMapKey") {
							t.Errorf("Observation Rule comment must not contain +listMapKey: %s", v)
						}
					},
					"ObservationInjectedKeyNoDefault": func(t *testing.T, comments map[string]string) {
						t.Helper()
						v := comments["example.RuleObservation:RuleIndex"]
						if strings.Contains(v, "+kubebuilder:default") {
							t.Errorf("Observation RuleIndex comment must not contain +kubebuilder:default: %s", v)
						}
					},
				},
			},
		},
	}
	for n, tc := range cases {
		t.Run(n, func(t *testing.T) {
			if tc.args.setupFunc != nil {
				tc.args.setupFunc(tc.args.cfg)
			}
			builder := NewBuilder(types.NewPackage("example", ""), tc.args.crdScope)
			g, err := builder.Build(tc.cfg)

			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Fatalf("Build(...): -want error, +got error: %s", diff)
			}
			if g.ForProviderType != nil {
				if diff := cmp.Diff(tc.want.forProvider, g.ForProviderType.Obj().String()); diff != "" {
					t.Fatalf("Build(...): -want forProvider, +got forProvider: %s", diff)
				}
			}
			if g.AtProviderType != nil {
				if diff := cmp.Diff(tc.want.atProvider, g.AtProviderType.Obj().String()); diff != "" {
					t.Fatalf("Build(...): -want atProvider, +got atProvider: %s", diff)
				}
			}
			if diff := cmp.Diff(tc.want.validationRules, g.ValidationRules); diff != "" {
				t.Fatalf("Build(...): -want validationRules, +got validationRules: %s", diff)
			}
			for checkName, checkFn := range tc.want.commentChecks {
				t.Run(checkName, func(t *testing.T) {
					checkFn(t, g.Comments)
				})
			}
			for checkName, checkFn := range tc.want.typeChecks {
				t.Run(checkName, func(t *testing.T) {
					checkFn(t, g)
				})
			}
		})
	}
}

// structAt walks from a generated struct type through the named fields,
// unwrapping any slices and pointers between them, and returns the struct the
// last field's type denotes.
func structAt(t *testing.T, start types.Type, fields ...string) *types.Struct {
	t.Helper()
	cur := start
	for _, fname := range fields {
		for {
			switch x := cur.(type) {
			case *types.Slice:
				cur = x.Elem()
				continue
			case *types.Pointer:
				cur = x.Elem()
				continue
			}
			break
		}
		st, ok := cur.Underlying().(*types.Struct)
		if !ok {
			t.Fatalf("field %q: reached %s, not a struct", fname, cur)
		}
		f := fieldOf(t, st, fname)
		cur = f.Type()
	}
	for {
		switch x := cur.(type) {
		case *types.Slice:
			cur = x.Elem()
			continue
		case *types.Pointer:
			cur = x.Elem()
			continue
		}
		break
	}
	st, ok := cur.Underlying().(*types.Struct)
	if !ok {
		t.Fatalf("reached %s, not a struct", cur)
	}
	return st
}

// fieldOf returns the named field of a generated struct, failing if absent.
func fieldOf(t *testing.T, st *types.Struct, name string) *types.Var {
	t.Helper()
	for i := 0; i < st.NumFields(); i++ {
		if st.Field(i).Name() == name {
			return st.Field(i)
		}
	}
	var have []string
	for i := 0; i < st.NumFields(); i++ {
		have = append(have, st.Field(i).Name())
	}
	t.Fatalf("field %q not found, have: %s", name, strings.Join(have, "; "))
	return nil
}

func TestBuildFieldTypeOverride(t *testing.T) {
	type want struct {
		forProvider  string
		initProvider string
		observation  string
		errContains  string
	}
	cases := map[string]struct {
		reason string
		cfg    func(t *testing.T) *config.Resource
		want   want
	}{
		"ScalarOverrideAppliesToAllAPIs": {
			reason: "Overriding a scalar field's type replaces it across forProvider, initProvider and observation.",
			cfg: func(t *testing.T) *config.Resource {
				r := config.DefaultResource("test_resource", &schema.Resource{
					Schema: map[string]*schema.Schema{
						"enabled": {
							Type:     schema.TypeBool,
							Optional: true,
						},
					},
				}, nil, nil)
				r.Kind = ""
				if err := r.OverrideScalarFieldType("enabled", NewStringOrBoolType()); err != nil {
					t.Fatalf("cannot override the type of the scalar field at path %q: %v", "enabled", err)
				}
				return r
			},
			want: want{
				forProvider:  `type example.Parameters struct{Enabled *github.com/crossplane/upjet/v2/pkg/types.StringOrBool "json:\"enabled,omitempty\" tf:\"enabled,omitempty\""}`,
				initProvider: `type example.InitParameters struct{Enabled *github.com/crossplane/upjet/v2/pkg/types.StringOrBool "json:\"enabled,omitempty\" tf:\"enabled,omitempty\""}`,
				observation:  `type example.Observation struct{Enabled *github.com/crossplane/upjet/v2/pkg/types.StringOrBool "json:\"enabled,omitempty\" tf:\"enabled,omitempty\""}`,
			},
		},
		"NonScalarOverrideErrors": {
			reason: "Overriding a non-scalar (collection) field's type is a generation-time error.",
			cfg: func(t *testing.T) *config.Resource {
				sch := &schema.Resource{
					Schema: map[string]*schema.Schema{
						"settings": {
							Type:     schema.TypeString,
							Optional: true,
						},
					},
				}
				r := config.DefaultResource("test_resource", sch, nil, nil)
				r.Kind = ""
				if err := r.OverrideScalarFieldType("settings", NewStringOrBoolType()); err != nil {
					t.Fatalf("cannot override the type of the field at path %q: %v", "settings", err)
				}
				// config.Resource.OverrideScalarFieldType rejects the
				// non-scalar paths, so the field is turned into a collection
				// only after the override has been configured to exercise the
				// generation-time check. This could happen due to a schema traverser
				// or due to other Terraform schema mutators.
				sch.Schema["settings"] = &schema.Schema{
					Type:     schema.TypeList,
					Optional: true,
					Elem: &schema.Resource{
						Schema: map[string]*schema.Schema{
							"size": {
								Type:     schema.TypeInt,
								Optional: true,
							},
						},
					},
				}
				return r
			},
			want: want{
				errContains: `field at path "settings" with Terraform type TypeList specified for OverrideScalarFieldType is not scalar, only scalar field types can be overridden`,
			},
		},
	}
	for n, tc := range cases {
		t.Run(n, func(t *testing.T) {
			builder := NewBuilder(types.NewPackage("example", ""), CRDScopeCluster)
			g, err := builder.Build(tc.cfg(t))

			if tc.want.errContains != "" {
				if err == nil {
					t.Fatalf("%s\nBuild(...): expected an error containing %q, got nil", tc.reason, tc.want.errContains)
				}
				if !strings.Contains(err.Error(), tc.want.errContains) {
					t.Errorf("%s\nBuild(...): error %q does not contain %q", tc.reason, err.Error(), tc.want.errContains)
				}
				return
			}

			if err != nil {
				t.Fatalf("%s\nBuild(...): unexpected error: %v", tc.reason, err)
			}
			if diff := cmp.Diff(tc.want.forProvider, g.ForProviderType.Obj().String()); diff != "" {
				t.Errorf("%s\nBuild(...): -want forProvider, +got forProvider:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.initProvider, g.InitProviderType.Obj().String()); diff != "" {
				t.Errorf("%s\nBuild(...): -want initProvider, +got initProvider:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.observation, g.AtProviderType.Obj().String()); diff != "" {
				t.Errorf("%s\nBuild(...): -want observation, +got observation:\n%s", tc.reason, diff)
			}
		})
	}
}
