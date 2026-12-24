// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"fmt"
	"go/types"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/upjet/v2/pkg/config/conversion"
	"github.com/crossplane/upjet/v2/pkg/registry"
	"github.com/crossplane/upjet/v2/pkg/types/markers/kubebuilder"
	"github.com/crossplane/upjet/v2/pkg/types/structtag"
)

// A ListType is a type of list.
type ListType string

// Types of lists.
const (
	// ListTypeAtomic means the entire list is replaced during merge. At any
	// point in time, a single manager owns the list.
	ListTypeAtomic ListType = "atomic"

	// ListTypeSet can be granularly merged, and different managers can own
	// different elements in the list. The list can include only scalar
	// elements.
	ListTypeSet ListType = "set"

	// ListTypeMap can be granularly merged, and different managers can own
	// different elements in the list. The list can include only nested types
	// (i.e. objects).
	ListTypeMap ListType = "map"
)

// A MapType is a type of map.
type MapType string

// Types of maps.
const (
	// MapTypeAtomic means that the map can only be entirely replaced by a
	// single manager.
	MapTypeAtomic MapType = "atomic"

	// MapTypeGranular means that the map supports separate managers updating
	// individual fields.
	MapTypeGranular MapType = "granular"
)

// A StructType is a type of struct.
type StructType string

// Struct types.
const (
	// StructTypeAtomic means that the struct can only be entirely replaced by a
	// single manager.
	StructTypeAtomic StructType = "atomic"

	// StructTypeGranular means that the struct supports separate managers
	// updating individual fields.
	StructTypeGranular StructType = "granular"
)

// ResourceType represents the upjet-based provider managed resource's
// type such as a Terraform Plugin SDKv2 resource or CLI resource.
type ResourceType string

const (
	// ResourceTypeTerraformSDK represents Terraform-based resources
	// reconciled with the Terraform plugin SDKv2.
	ResourceTypeTerraformSDK ResourceType = "tf_plugin_sdkv2"

	// ResourceTypeTerraformFramework represents Terraform-based resources
	// reconciled with the modern Terraform plugin framework.
	ResourceTypeTerraformFramework ResourceType = "tf_plugin_framework"

	// ResourceTypeTerraformCLI represents Terraform-based resources
	// reconciled with the Terraform CLI.
	ResourceTypeTerraformCLI ResourceType = "tf_cli"

	// ResourceTypeUnknown represents an unknown type.
	ResourceTypeUnknown ResourceType = ""
)

// SetIdentifierArgumentsFn sets the name of the resource in Terraform attributes map,
// i.e. Main HCL file.
type SetIdentifierArgumentsFn func(base map[string]any, externalName string)

// NopSetIdentifierArgument does nothing. It's useful for cases where the external
// name is calculated by provider and doesn't have any effect on spec fields.
var NopSetIdentifierArgument SetIdentifierArgumentsFn = func(_ map[string]any, _ string) {}

// GetIDFn returns the ID to be used in TF State file, i.e. "id" field in
// terraform.tfstate.
type GetIDFn func(ctx context.Context, externalName string, parameters map[string]any, terraformProviderConfig map[string]any) (string, error)

// ExternalNameAsID returns the name to be used as ID in TF State file.
var ExternalNameAsID GetIDFn = func(_ context.Context, externalName string, _ map[string]any, _ map[string]any) (string, error) {
	return externalName, nil
}

// GetExternalNameFn returns the external name extracted from the TF State.
type GetExternalNameFn func(tfstate map[string]any) (string, error)

// IDAsExternalName returns the TF State ID as external name.
var IDAsExternalName GetExternalNameFn = func(tfstate map[string]any) (string, error) {
	switch id := tfstate["id"].(type) {
	case string:
		if id != "" {
			return id, nil
		}
	case float64:
		// Terraform's plugin-SDK always stores `id` as a string, but
		// plugin-framework providers may declare it as a number, and Terraform
		// writes it back into the state with that type. External names are
		// always strings, so render the number without an exponent or a
		// trailing decimal point. Note that ids beyond 2^53 cannot round-trip
		// through a float64 and are rejected below rather than silently
		// truncated to a wrong identifier.
		if id == math.Trunc(id) && math.Abs(id) <= maxExactFloat64Int {
			return strconv.FormatFloat(id, 'f', -1, 64), nil
		}
		return "", errors.Errorf("id in tfstate is not an exactly representable integer: %v", id)
	}
	return "", errors.New("cannot find id in tfstate")
}

// maxExactFloat64Int is the largest integer a float64 represents exactly (2^53).
// Past it, JSON decoding into a float64 loses precision, so an id read back from
// the state could differ from the real one.
const maxExactFloat64Int = 1 << 53

// AdditionalConnectionDetailsFn functions adds custom keys to connection details
// secret using input terraform attributes
type AdditionalConnectionDetailsFn func(attr map[string]any) (map[string][]byte, error)

// NopAdditionalConnectionDetails does nothing, when no additional connection
// details configuration function provided.
var NopAdditionalConnectionDetails AdditionalConnectionDetailsFn = func(_ map[string]any) (map[string][]byte, error) {
	return nil, nil
}

// ExternalName contains all information that is necessary for naming operations,
// such as removal of those fields from spec schema and calling Configure function
// to fill attributes with information given in external name.
type ExternalName struct {
	// SetIdentifierArgumentFn sets the name of the resource in Terraform argument
	// map. In many cases, there is a field called "name" in the HCL schema, however,
	// there are cases like RDS DB Cluster where the name field in HCL is called
	// "cluster_identifier". This function is the place that you can take external
	// name and assign it to that specific key for that resource type.
	SetIdentifierArgumentFn SetIdentifierArgumentsFn

	// GetExternalNameFn returns the external name extracted from TF State. In most cases,
	// "id" field contains all the information you need. You'll need to extract
	// the format that is decided for external name annotation to use.
	// For example the following is an Azure resource ID:
	// /subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/mygroup1
	// The function should return "mygroup1" so that it can be used to set external
	// name if it was not set already.
	GetExternalNameFn GetExternalNameFn

	// GetIDFn returns the string that will be used as "id" key in TF state. In
	// many cases, external name format is the same as "id" but when it is not
	// we may need information from other places to construct it. For example,
	// the following is an Azure resource ID:
	// /subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/mygroup1
	// The function here should use information from supplied arguments to
	// construct this ID, i.e. "mygroup1" from external name, subscription ID
	// from terraformProviderConfig, and others from parameters map if needed.
	GetIDFn GetIDFn

	// GetImportIDFn optionally returns the ID to pass to "terraform import".
	// Some providers use a different ID format for import than for the state
	// "id" field (e.g. plain text vs base64-encoded compound keys). When nil,
	// GetIDFn is used for both import and state (preserving existing behavior).
	GetImportIDFn GetIDFn

	// OmittedFields are the ones you'd like to be removed from the schema since
	// they are specified via external name. For example, if you set
	// "cluster_identifier" in SetIdentifierArgumentFn, then you need to omit
	// that field.
	// You can omit only the top level fields.
	// No field is omitted by default.
	OmittedFields []string

	// DisableNameInitializer allows you to specify whether the name initializer
	// that sets external name to metadata.name if none specified should be disabled.
	// It needs to be disabled for resources whose external identifier is randomly
	// assigned by the provider, like AWS VPC where it gets vpc-21kn123 identifier
	// and not let you name it.
	DisableNameInitializer bool

	// IdentifierFields are the fields that are used to construct external
	// resource identifier. We need to know these fields no matter what the
	// management policy is including the Observe Only, different from other
	// (required) fields.
	IdentifierFields []string

	// IsNotFoundDiagnosticFn determines whether the diagnostics
	// returned by the TF provider ReadResource call should be
	// treated as the external resource was not found.
	// Valid only for TF Plugin Framework resources.
	// Most resources won't need this, configure when needed.
	// Some TF Plugin Framework resource Read implementations return
	// error-severity diagnostics when external resource does not exist,
	// instead of just returning an empty state.
	// This function should return `true` when you want to
	// "ignore" the supplied diagnostics, i.e. they
	// correspond to "resource not found".
	IsNotFoundDiagnosticFn func(diags []*tfprotov6.Diagnostic) bool

	// TFPluginFrameworkOptions represents options related to Terraform plugin
	// framework resources.
	TFPluginFrameworkOptions TFPluginFrameworkOptions
}

// TFPluginFrameworkOptions are external-name configuration options that
// are specific to Terraform plugin framework resources.
type TFPluginFrameworkOptions struct {
	// ComputedIdentifierAttributes is the list of computed Terraform identifier
	// attribute names for a framework resource. When set,
	// these computed identifier attributes will be ignored from the desired
	// state when calculating the drifts between the desired and actual states.
	ComputedIdentifierAttributes []string
}

// References represents reference resolver configurations for the fields of a
// given resource. Key should be the field path of the field to be referenced.
// The key is the Terraform field path of the field to be referenced.
// Example: "vpc_id" or "forwarding_rule.certificate_name" in case of nested
// in another object.
type References map[string]Reference

// Reference represents the Crossplane options used to generate
// reference resolvers for fields
type Reference struct {
	// Type is the Go type name of the CRD if it is in the same package or
	// <package-path>.<type-name> if it is in a different package.
	//
	// Deprecated: Type is deprecated in favor of TerraformName, which provides
	// a more stable and less error-prone API compared to Type. TerraformName
	// will automatically handle name & version configurations that will affect
	// the generated cross-resource reference. This is crucial especially if the
	// provider generates multiple versions for its MR APIs.
	Type string
	// TerraformName is the name of the Terraform resource
	// which will be referenced. The supplied resource name is
	// converted to a type name of the corresponding CRD using
	// the configured TerraformTypeMapper.
	TerraformName string
	// Extractor is the function to be used to extract value from the
	// referenced type. Defaults to getting external name.
	// Optional
	Extractor string
	// RefFieldName is the field name for the Reference field. Defaults to
	// <field-name>Ref or <field-name>Refs.
	// Optional
	RefFieldName string
	// SelectorFieldName is the Go field name for the Selector field. Defaults to
	// <field-name>Selector.
	// Optional
	SelectorFieldName string
}

// Sensitive represents configurations to handle sensitive information
type Sensitive struct {
	// AdditionalConnectionDetailsFn is the path for function adding additional
	// connection details keys
	AdditionalConnectionDetailsFn AdditionalConnectionDetailsFn

	// fieldPaths keeps the mapping of sensitive fields in Terraform schema with
	// terraform field path as key and xp field path as value.
	fieldPaths map[string]string
}

// LateInitializer represents configurations that control
// late-initialization behaviour
type LateInitializer struct {
	// IgnoredFields are the field paths to be skipped during
	// late-initialization. Similar to other configurations, these paths are
	// Terraform field paths concatenated with dots. For example, if we want to
	// ignore "ebs" block in "aws_launch_template", we should add
	// "block_device_mappings.ebs".
	IgnoredFields []string

	// ConditionalIgnoredFields are the field paths to be skipped during
	// late-initialization if they are filled in spec.initProvider.
	ConditionalIgnoredFields []string

	// ignoredCanonicalFieldPaths are the Canonical field paths to be skipped
	// during late-initialization. This is filled using the `IgnoredFields`
	// field which keeps Terraform paths by converting them to Canonical paths.
	ignoredCanonicalFieldPaths []string

	// conditionalIgnoredCanonicalFieldPaths are the Canonical field paths to be
	// skipped during late-initialization if they are filled in spec.initProvider.
	// This is filled using the `ConditionalIgnoredFields` field which keeps
	// Terraform paths by converting them to Canonical paths.
	conditionalIgnoredCanonicalFieldPaths []string
}

// GetIgnoredCanonicalFields returns the ignoredCanonicalFields
func (l *LateInitializer) GetIgnoredCanonicalFields() []string {
	return l.ignoredCanonicalFieldPaths
}

// AddIgnoredCanonicalFields sets ignored canonical fields
func (l *LateInitializer) AddIgnoredCanonicalFields(cf string) {
	if l.ignoredCanonicalFieldPaths == nil {
		l.ignoredCanonicalFieldPaths = make([]string, 0)
	}
	l.ignoredCanonicalFieldPaths = append(l.ignoredCanonicalFieldPaths, cf)
}

// GetConditionalIgnoredCanonicalFields returns the conditionalIgnoredCanonicalFieldPaths
func (l *LateInitializer) GetConditionalIgnoredCanonicalFields() []string {
	return l.conditionalIgnoredCanonicalFieldPaths
}

// AddConditionalIgnoredCanonicalFields sets conditional ignored canonical fields
func (l *LateInitializer) AddConditionalIgnoredCanonicalFields(cf string) {
	if l.conditionalIgnoredCanonicalFieldPaths == nil {
		l.conditionalIgnoredCanonicalFieldPaths = make([]string, 0)
	}
	l.conditionalIgnoredCanonicalFieldPaths = append(l.conditionalIgnoredCanonicalFieldPaths, cf)
}

// GetFieldPaths returns the fieldPaths map for Sensitive
func (s *Sensitive) GetFieldPaths() map[string]string {
	return s.fieldPaths
}

// AddFieldPath adds the given tf path and xp path to the fieldPaths map.
func (s *Sensitive) AddFieldPath(tf, xp string) {
	if s.fieldPaths == nil {
		s.fieldPaths = make(map[string]string)
	}
	s.fieldPaths[tf] = xp
}

// OperationTimeouts allows configuring resource operation timeouts:
// https://www.terraform.io/language/resources/syntax#operation-timeouts
// Please note that, not all resources support configuring timeouts.
type OperationTimeouts struct {
	Read   time.Duration
	Create time.Duration
	Update time.Duration
	Delete time.Duration
}

// NewInitializerFn returns the Initializer with a client.
type NewInitializerFn func(client client.Client) managed.Initializer

// TagInitializer returns a tagger to use default tag initializer.
var TagInitializer NewInitializerFn = func(client client.Client) managed.Initializer {
	return NewTagger(client, "tags")
}

// Tagger implements the Initialize function to set external tags
type Tagger struct {
	kube      client.Client
	fieldName string
}

// NewTagger returns a Tagger object.
func NewTagger(kube client.Client, fieldName string) *Tagger {
	return &Tagger{kube: kube, fieldName: fieldName}
}

// Initialize is a custom initializer for setting external tags
func (t *Tagger) Initialize(ctx context.Context, mg xpresource.Managed) error {
	if sets.New[xpv2.ManagementAction](mg.GetManagementPolicies()...).Equal(sets.New[xpv2.ManagementAction](xpv2.ManagementActionObserve)) {
		// We don't want to add tags to the spec.forProvider if the resource is
		// only being Observed.
		return nil
	}
	paved, err := fieldpath.PaveObject(mg)
	if err != nil {
		return err
	}
	pavedByte, err := setExternalTagsWithPaved(xpresource.GetExternalTags(mg), paved, t.fieldName)
	if err != nil {
		return err
	}
	// Note that the unmarshal below merges the external tags into the
	// existing tags map instead of replacing it, so the user's own tags are
	// preserved. This also means we cannot compare the paved bytes to decide
	// whether anything changed; we have to compare the managed resource
	// itself, before and after the merge.
	before := mg.DeepCopyObject()
	if err := json.Unmarshal(pavedByte, mg); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(before, mg) {
		// The external tags are already in the spec. Initialize is called on
		// every reconcile, so without this check we would issue a no-op update
		// request for every managed resource on every poll.
		return nil
	}
	if err := t.kube.Update(ctx, mg); err != nil {
		return err
	}
	return nil
}

func setExternalTagsWithPaved(externalTags map[string]string, paved *fieldpath.Paved, fieldName string) ([]byte, error) {
	tags := map[string]*string{
		xpresource.ExternalResourceTagKeyKind:     ptr.To(externalTags[xpresource.ExternalResourceTagKeyKind]),
		xpresource.ExternalResourceTagKeyName:     ptr.To(externalTags[xpresource.ExternalResourceTagKeyName]),
		xpresource.ExternalResourceTagKeyProvider: ptr.To(externalTags[xpresource.ExternalResourceTagKeyProvider]),
	}

	if err := paved.SetValue(fmt.Sprintf("spec.forProvider.%s", fieldName), tags); err != nil {
		return nil, err
	}
	pavedByte, err := paved.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return pavedByte, nil
}

type InjectedKey struct {
	Key          string
	DefaultValue string
	// Description is the OpenAPI schema description for the injected list-map key field.
	// If empty, defaults to a standard description about server-side apply merge behavior.
	Description string
}

// ListMapKeys is the list map keys when the server-side apply merge strategy
// islistType=map.
type ListMapKeys struct {
	// InjectedKey can be used to inject the specified index key
	// into the generated CRD schema for the list object when
	// the SSA merge strategy for the parent list is `map`.
	// If a non-zero `InjectedKey` is specified, then a field of type string with
	// the specified name is injected into the Terraform schema and used as
	// a list map key together with any other existing keys specified in `Keys`.
	InjectedKey InjectedKey
	// Keys is the set of list map keys to be used while SSA merges list items.
	// If InjectedKey is non-zero, then it's automatically put into Keys and
	// you must not specify the InjectedKey in Keys explicitly.
	Keys []string
}

// ListMergeStrategy configures the corresponding field as list
// and configures its server-side apply merge strategy.
type ListMergeStrategy struct {
	// ListMapKeys is the list map keys when the SSA merge strategy is
	// `listType=map`.  The keys specified here must be a set of scalar Terraform
	// argument names to be used as the list map keys for the object list.
	ListMapKeys ListMapKeys
	// MergeStrategy is the SSA merge strategy for an object list. Valid values
	// are: `atomic`, `set` and `map`
	MergeStrategy ListType
}

// MergeStrategy configures the server-side apply merge strategy for the
// corresponding field. One and only one of the pointer members can be set
// and the specified merge strategy configuration must match the field's
// type, e.g., you cannot set MapMergeStrategy for a field of type list.
type MergeStrategy struct {
	ListMergeStrategy   ListMergeStrategy
	MapMergeStrategy    MapType
	StructMergeStrategy StructType
}

// ServerSideApplyMergeStrategies configures the server-side apply merge strategy
// for the field at the specified path as the map key. The key is
// a Terraform configuration argument path such as a.b.c, without any
// index notation (i.e., array/map components do not need indices).
// It's an error to set a configuration option which does not match
// the object type at the specified path or to leave the corresponding
// configuration entry empty. For example, if the field at path a.b.c is
// a list, then ListMergeStrategy must be set and it should be the only
// configuration entry set.
type ServerSideApplyMergeStrategies map[string]MergeStrategy

// VersionDeprecation holds deprecation metadata for a specific API version.
// This information is used to generate Kubernetes CRD deprecation warnings
// and to track the deprecation lifecycle according to the API versioning policy.
type VersionDeprecation struct {
	// Warning is the deprecation warning message shown to users when they
	// interact with the deprecated API version. This message should explain
	// which version to migrate to and any important migration considerations.
	// Maps to the +kubebuilder:deprecatedversion:warning marker in generated CRDs.
	Warning string

	// DeprecationRelease indicates which provider release deprecated this version.
	// Format: "v1.2.3"
	DeprecationRelease string

	// PlannedRemovalRelease indicates the provider release in which this version
	// is planned to be removed. According to the versioning policy, a version must
	// remain deprecated for at least one release before removal.
	// Format: "v1.3.0"
	PlannedRemovalRelease string
}

// Resource is the set of information that you can override at different steps
// of the code generation pipeline.
type Resource struct {
	// Name is the name of the resource type in Terraform,
	// e.g. aws_rds_cluster.
	Name string

	// TerraformResource is the Terraform representation of the
	// Terraform Plugin SDKv2 based resource.
	TerraformResource *schema.Resource

	// TerraformPluginFrameworkResource is the Terraform representation
	// of the TF Plugin Framework based resource
	TerraformPluginFrameworkResource fwresource.Resource

	// ShortGroup is the short name of the API group of this CRD. The full
	// CRD API group is calculated by adding the group suffix of the provider.
	// For example, ShortGroup could be `ec2` where group suffix of the
	// provider is `aws.crossplane.io` and in that case, the full group would
	// be `ec2.aws.crossplane.io`
	ShortGroup string

	// Version is the API version being generated for the corresponding CRD.
	Version string

	// PreviousVersions is the list of API versions previously generated for this
	// resource for multi-versioned managed resources. upjet will attempt to load
	// the type definitions from these previous versions if configured.
	//
	// This field is optional in the API and managed by provider maintainers. Providers
	// may choose not to set PreviousVersions even when multiple API versions exist,
	// as they may manage version history through other means.
	//
	// However, this is not recommended. For the code generation pipeline to function
	// correctly and as intended, the relevant field is expected to be properly configured.
	//
	// If PreviousVersions is not configured, the defaulting behavior of
	// GetServedVersions() will only include the current Version. Provider maintainers
	// using SetServedVersions() with incomplete PreviousVersions must ensure they
	// explicitly list all versions they want served.
	//
	// Please consider the post processor hooks like for storage, deprecation and served
	// version management also relies on the PreviousVersions.
	PreviousVersions []string

	// SingletonListVersions is the subset of this resource's served API
	// versions (Version and/or entries of PreviousVersions) whose generated
	// CRD Go types predate the singleton-list-to-embedded-object conversion:
	// at the paths in TFListConversionPaths(), these versions' types still
	// declare a Terraform-shaped list rather than an embedded object.
	//
	// A version's shape is a historical fact fixed at the point its CRD type
	// was last (re)generated, and previous versions are loaded as-is from
	// their committed source rather than regenerated - see
	// VersionGenerator.InsertPreviousObjects - so it cannot be recovered by
	// inspecting the current Terraform schema or SchemaElementOptions, both
	// of which only describe the shape Version uses today. Provider
	// maintainers are expected to record it explicitly, at the same point
	// they already configure Version/PreviousVersions/CRDStorageVersion for
	// a resource whose CRD once used the legacy shape.
	//
	// Defaults to empty, which is correct whenever every served version
	// shares the same shape - the common case, and always true for a
	// resource with a single served version. It only needs an entry for a
	// version that is both currently served and genuinely legacy-shaped;
	// a version that predates the embedding but is no longer served needs no
	// entry, since it can never appear in a request.
	//
	// Consumers that need to exchange data with the Terraform layer at a
	// specific served version - such as upjet's diff server, which can be
	// asked to plan any served version rather than only the one the
	// controller reconciles - use this to decide, per request, whether the
	// singleton-list conversion applies: skip it for a version listed here,
	// and apply it (constructing it from TFListConversionPaths() if the
	// reconciler's own TerraformConversions does not already carry it)
	// otherwise.
	SingletonListVersions []string

	// servedVersions specifies which API versions should be served by the API server.
	// If empty or nil, all versions (Version + PreviousVersions) are served by default
	// for backward compatibility. This allows explicit control over which versions are
	// available during lifecycle transitions (e.g., removing a deprecated version).
	//
	// This field is unexported to enforce validation through SetServedVersions().
	// Use SetServedVersions() to configure and GetServedVersions() to access with
	// proper defaulting behavior.
	//
	// Example usage:
	//   resource.Version = "v1beta2"
	//   resource.PreviousVersions = []string{"v1beta1"}
	//   resource.SetServedVersions([]string{"v1beta2", "v1beta1"})  // Both served during bridge
	//   resource.SetServedVersions([]string{"v1beta2"})  // Only v1beta2 served after removal
	servedVersions []string

	// deprecatedVersions maps API versions to their deprecation configuration.
	// The key is the version string (e.g., "v1beta1"), and the value contains
	// deprecation metadata including warning messages and release information.
	//
	// This field is unexported to enforce validation through SetDeprecatedVersion().
	// Use SetDeprecatedVersion() or SetDeprecatedVersions() to configure, and
	// GetDeprecatedVersions() or IsVersionDeprecated() to access.
	//
	// Example usage:
	//   resource.SetDeprecatedVersion("v1beta1", VersionDeprecation{
	//       Warning: "v1beta1 is deprecated. Please migrate to v1beta2.",
	//       DeprecationRelease: "v1.5.0",
	//       PlannedRemovalRelease: "v1.7.0",
	//   })
	//
	// This information will be used to generate the +kubebuilder:deprecatedversion
	// marker in the CRD, which causes the Kubernetes API server to emit warnings
	// when clients interact with the deprecated version.
	deprecatedVersions map[string]VersionDeprecation

	// ControllerReconcileVersion is the CRD API version the associated
	// controller will watch & reconcile. If left unspecified,
	// defaults to the value of Version. This configuration parameter
	// can be used to have a controller use an older
	// API version of the generated CRD instead of the API version being
	// generated. Because this configuration parameter's value defaults to
	// the value of Version, by default the controllers will reconcile the
	// currently generated API versions of their associated CRs.
	//
	// Deprecated: ControllerReconcileVersion is deprecated and will be removed
	// in a future release. Controllers should always reconcile using the latest
	// available CRD version to avoid complexity in runtime conversion logic.
	// When this field differs from Version, additional runtime overhead is
	// incurred for field conversions between API versions via annotations.
	// The recommended approach is to always keep ControllerReconcileVersion
	// equal to Version.
	ControllerReconcileVersion string

	// Kind is the kind of the CRD.
	Kind string

	// UseAsync should be enabled for resource whose creation and/or deletion
	// takes more than 1 minute to complete such as Kubernetes clusters or
	// databases.
	UseAsync bool

	// InitializerFns specifies the initializer functions to be used
	// for this Resource.
	// Each initializer must save any changes it makes to the managed resource.
	InitializerFns []NewInitializerFn

	// OperationTimeouts allows configuring resource operation timeouts.
	OperationTimeouts OperationTimeouts

	// ExternalName allows you to specify a custom ExternalName.
	ExternalName ExternalName

	// References keeps the configuration to build cross resource references
	References References

	// Sensitive keeps the configuration to handle sensitive information
	Sensitive Sensitive

	// LateInitializer configuration to control late-initialization behaviour
	LateInitializer LateInitializer

	// MetaResource is the metadata associated with the resource scraped from
	// the Terraform registry.
	MetaResource *registry.Resource

	// Path is the resource path for the API server endpoint. It defaults to
	// the plural name of the generated CRD. Overriding this sets both the
	// path and the plural name for the generated CRD.
	Path string

	// SchemaElementOptions is a map from the schema element paths to
	// SchemaElementOption for configuring options for schema elements.
	SchemaElementOptions SchemaElementOptions

	// crdStorageVersion is the CRD storage API version.
	// Use Resource.CRDStorageVersion to read the configured storage version
	// which implements a defaulting to the current version being generated
	// for backwards compatibility. This field is not exported to enforce
	// defaulting, which is needed for backwards-compatibility.
	crdStorageVersion string

	// crdHubVersion is the conversion hub API version for the generated CRD.
	// Use Resource.CRDHubVersion to read the configured hub version
	// which implements a defaulting to the current version being generated
	// for backwards compatibility. This field is not exported to enforce
	// the defaulting behavior, which is needed for backwards-compatibility.
	crdHubVersion string

	// listConversionPaths maps the Terraform field paths of embedded objects
	// that need to be converted into singleton lists (lists of
	// at most one element) at runtime, to the corresponding CRD paths.
	// Such fields are lists in the Terraform schema, however upjet generates
	// them as nested objects, and we need to convert them back to lists
	// at runtime before passing them to the Terraform stack and lists into
	// embedded objects after reading the state from the Terraform stack.
	listConversionPaths map[string]string

	// TfStatusConversionPaths is a list of status field paths that should be moved
	// to annotations when they don't exist in the CRD's status.atProvider schema.
	// This is used for API version compatibility when controllers run older API versions.
	//
	// Context: When a new status field is added in a newer API version, and Terraform
	// returns this field in its state, controllers running older API versions won't
	// have this field in their status.atProvider Go types. These field values would
	// be lost during TF state to CRD status conversion.
	//
	// By listing these field paths here, the MoveTFStateValuesToAnnotation function
	// will automatically store them in annotation ("internal.upjet.crossplane.io/field-conversions")
	// when the field doesn't exist in the status schema, preventing data loss.
	//
	// Format: "status.atProvider.fieldName" (in camelCase)
	//
	// Example:
	//   TfStatusConversionPaths: []string{
	//       "status.atProvider.newStatusField",
	//       "status.atProvider.anotherNewField",
	//   }
	//
	// When the field doesn't exist in the old API version's status.atProvider,
	// it will be stored as annotation["internal.upjet.crossplane.io/field-conversions"].
	//
	// Please note that these paths are CRD fieldpaths. Therefore, they actually
	// describe a particular version's fieldset. This configuration doesn't
	// distinguish versions.
	TfStatusConversionPaths []string

	// dynamicAttributeConversionPaths is a list of CRD field paths,
	// of attributes that are TF dynamic pseudo-types. Such attributes include
	// both their implicit type and value info in their Terraform state
	// representation. Therefore, they need conversion before passing them to
	// Terraform stack at runtime.
	dynamicAttributeConversionPaths []string

	// TerraformConfigurationInjector allows a managed resource to inject
	// configuration values in the Terraform configuration map obtained by
	// deserializing its `spec.forProvider` value. Managed resources can
	// use this resource configuration option to inject Terraform
	// configuration parameters into their deserialized configuration maps,
	// if the deserialization skips certain fields.
	TerraformConfigurationInjector ConfigurationInjector

	// TerraformCustomDiff allows a resource.Terraformed to customize how its
	// Terraform InstanceDiff is computed during reconciliation.
	TerraformCustomDiff CustomDiff

	// TerraformPluginFrameworkIsStateEmptyFn allows customizing the logic
	// for determining whether a Terraform Plugin Framework state value should
	// be considered empty/nil for resource existence checks. If not set, the
	// default behavior uses tfStateValue.IsNull().
	TerraformPluginFrameworkIsStateEmptyFn TerraformPluginFrameworkIsStateEmptyFn

	// ServerSideApplyMergeStrategies configures the server-side apply merge
	// strategy for the fields at the given map keys. The map key is
	// a Terraform configuration argument path such as a.b.c, without any
	// index notation (i.e., array/map components do not need indices).
	ServerSideApplyMergeStrategies ServerSideApplyMergeStrategies

	// Conversions is the list of CRD API conversion functions to be invoked
	// in-chain by the installed conversion Webhook for the generated CRD.
	// This list of conversion.Conversion registered here are responsible for
	// doing the conversions between the hub & spoke CRD API versions.
	Conversions []conversion.Conversion

	// TerraformConversions is the list of conversions to be invoked when passing
	// data from the Crossplane layer to the Terraform layer and when reading
	// data (state) from the Terraform layer to be used in the Crossplane layer.
	TerraformConversions []TerraformConversion

	// useTerraformPluginSDKClient indicates that a plugin SDK external client should
	// be generated instead of the Terraform CLI-forking client.
	useTerraformPluginSDKClient bool

	// useTerraformPluginFrameworkClient indicates that a Terraform
	// Plugin Framework external client should be generated instead of
	// the Terraform Plugin SDKv2 client.
	useTerraformPluginFrameworkClient bool

	// overrideGeneratedFieldType allows to manually override the type for the
	// generated field of a Resource at the specified Terraform path.
	// We only support type overrides for scalar fields currently.
	overrideGeneratedFieldType map[string]types.Type

	// OverrideFieldNames allows to manually override the relevant field name to
	// avoid possible Go struct name conflicts that may occur after Multiversion
	// CRDs support. During field generation, there may be fields with the same
	// struct name calculated in the same group. For example, let X and Y
	// resources in the same API group have a field named Tag. This field is an
	// object type and the name calculated for the struct to be generated is
	// TagParameters (for spec) for both resources. To avoid this conflict, upjet
	// looks at all previously created structs in the package during generation
	// and if there is a conflict, it puts the Kind name of the related resource
	// in front of the next one: YTagParameters.
	// With Multiversion CRDs support, the above conflict scenario cannot be
	// solved in the generator when the old API group is preserved and not
	// regenerated, because the generator does not know the object names in the
	// old version. For example, a new API version is generated for resource X. In
	// this case, no generation is done for the old version of X and when Y is
	// generated, the generator is not aware of the TagParameters in X and
	// generates TagParameters instead of YTagParameters. Thus, two object types
	// with the same name are generated in the same package. This can be overcome
	// by using this configuration API.
	// The key of the map indicates the name of the field that is generated and
	// causes the conflict, while the value indicates the name used to avoid the
	// conflict. By convention, also used in upjet, the field name is preceded by
	// the value of the generated Kind, for example:
	// "TagParameters": "ClusterTagParameters"
	//
	// Deprecated: OverrideFieldNames has been deprecated in favor of loading
	// the already existing type names from the older versions of the MR APIS
	// via the PreviousVersions API.
	OverrideFieldNames map[string]string

	// requiredFields are the fields that will be marked as required in the
	// generated CRD schema, although they are not required in the TF schema.
	requiredFields []string

	// UpdateLoopPrevention is a mechanism to prevent infinite reconciliation
	// loops. This is especially useful in cases where external services,
	// silently modify resource data without notifying the management layer
	// (e.g., sanitized XML fields).
	UpdateLoopPrevention UpdateLoopPrevention

	// AutoConversionRegistrationOptions controls the automatic registration of
	// API version conversion functions based on detected CRD schema changes.
	// See RegisterAutoConversions and ExcludeTypeChangesFromIdentity
	// for details on how these options are used.
	AutoConversionRegistrationOptions AutoConversionRegistrationOptions
}

// AutoConversionRegistrationOptions configures how automatic conversion function registration
// behaves for a specific resource. This allows fine-grained control over the automatic
// conversion system that detects breaking changes and registers appropriate conversions.
//
// The automatic conversion system (see pkg/config/conversion.go) processes CRD schema changes
// and registers conversion functions for:
// - Field additions/deletions (using annotation-based persistence)
// - Type changes (string↔number, string↔boolean)
//
// This struct provides three control mechanisms:
// 1. Complete opt-out via SkipAutoRegistration
// 2. Exclusion of specific paths from auto-registration
// 3. Tracking of paths excluded from identity conversion (populated automatically)
//
// Note: IdentityConversionExcludePaths is automatically populated by
// ExcludeTypeChangesFromIdentity and should not be manually set.
type AutoConversionRegistrationOptions struct {
	// SkipAutoRegistration completely disables automatic conversion registration for this resource.
	// When true, the resource will be skipped by RegisterAutoConversions.
	//
	// Use this when:
	//   - The resource has complex custom conversions that cannot be auto-generated
	//   - You want full manual control over all conversions for this resource
	//   - The automatic system produces incorrect conversions for this resource
	//
	// Default: false (auto-registration enabled)
	SkipAutoRegistration bool

	// IdentityConversionExcludePaths contains field paths that should be excluded from
	// identity conversion because their types changed between API versions.
	//
	// This field is AUTOMATICALLY POPULATED by ExcludeTypeChangesFromIdentity
	// and should not be manually set by resource configurations. It is used by:
	//   - Identity converters to skip type-changed fields during copying
	//   - Singleton list converters to avoid incompatible type conversions
	//
	// The paths in this slice use Terraform schema format (without spec.forProvider prefix).
	// Example: ["instanceType", "tags[*].value"]
	//
	// Technical note: Type-changed fields must be excluded from identity conversion
	// because direct field copying would fail when types don't match (e.g., copying
	// a string value into a number field). These fields are instead handled by
	// specialized type conversion functions.
	IdentityConversionExcludePaths []string

	// AutoRegisterExcludePaths specifies field paths that should be excluded from
	// automatic conversion registration, even if changes are detected.
	//
	// Use this to override automatic registration for specific fields when:
	//   - The automatic conversion is incorrect (e.g., wrong int vs float guess)
	//   - You need custom conversion logic for specific fields
	//   - You want to manually register conversions with special handling
	//
	// Paths must use the full CRD format including prefixes.
	// Example: []string{"spec.forProvider.configuration", "status.atProvider.metadata"}
	//
	// After excluding a path, you can manually register conversions:
	//   r.AutoConversionRegistrationOptions.AutoRegisterExcludePaths = []string{"spec.forProvider.price"}
	//   r.Conversions = append(r.Conversions,
	//       conversion.NewFieldTypeConversion("v1beta1", "v1beta2", "spec.forProvider.price", conversion.StringToFloat),
	//       conversion.NewFieldTypeConversion("v1beta2", "v1beta1", "spec.forProvider.price", conversion.FloatToString),
	//   )
	AutoRegisterExcludePaths []string
}

// UpdateLoopPrevention is an interface that defines the behavior to prevent
// update loops. Implementations of this interface are responsible for analyzing
// diffs and determining whether an update should be blocked or allowed.
type UpdateLoopPrevention interface {
	// UpdateLoopPreventionFunc analyzes a diff and decides whether the update
	// should be blocked. It returns a result containing a reason for blocking
	// the update if a loop is detected, or nil if the update can proceed.
	//
	// Parameters:
	// - diff: The diff object representing changes between the desired and
	// current state.
	// - mg: The managed resource that is being reconciled.
	//
	// Returns:
	// - *UpdateLoopPreventResult: Contains the reason for blocking the update
	// if a loop is detected.
	// - error: An error if there are issues analyzing the diff
	// (e.g., invalid data).
	UpdateLoopPreventionFunc(diff *terraform.InstanceDiff, mg xpresource.Managed) (*UpdateLoopPreventResult, error)
}

// UpdateLoopPreventResult provides the result of an update loop prevention
// check. If a loop is detected, it includes a reason explaining why the update
// was blocked.
type UpdateLoopPreventResult struct {
	// Reason provides a human-readable explanation of why the update was
	// blocked. This message can be displayed to the user or logged for
	// debugging purposes.
	Reason string
}

// RequiredFields returns slice of the marked as required fieldpaths.
func (r *Resource) RequiredFields() []string {
	return r.requiredFields
}

// ShouldUseTerraformPluginSDKClient returns whether to generate an SDKv2-based
// external client for this Resource.
func (r *Resource) ShouldUseTerraformPluginSDKClient() bool {
	return r.useTerraformPluginSDKClient
}

// ShouldUseTerraformPluginFrameworkClient returns whether to generate a
// Terraform Plugin Framework-based external client for this Resource.
func (r *Resource) ShouldUseTerraformPluginFrameworkClient() bool {
	return r.useTerraformPluginFrameworkClient
}

// CustomDiff customizes the computed Terraform InstanceDiff. This can be used
// in cases where, for example, changes in a certain argument should just be
// dismissed. The new InstanceDiff is returned along with any errors.
type CustomDiff func(diff *terraform.InstanceDiff, state *terraform.InstanceState, config *terraform.ResourceConfig) (*terraform.InstanceDiff, error)

// ConfigurationInjector is a function that injects Terraform configuration
// values from the specified managed resource into the specified configuration
// map. jsonMap is the map obtained by converting the `spec.forProvider` using
// the JSON tags and tfMap is obtained by using the TF tags.
type ConfigurationInjector func(jsonMap map[string]any, tfMap map[string]any) error

// TerraformPluginFrameworkIsStateEmptyFn is a function that determines whether
// a Terraform Plugin Framework state value should be considered empty/nil for the
// purpose of determining resource existence. This allows providers to implement
// custom logic to handle cases where the standard IsNull() check is insufficient,
// such as when provider interceptors add fields like region to all state values.
type TerraformPluginFrameworkIsStateEmptyFn func(ctx context.Context, tfStateValue tftypes.Value, resourceSchema rschema.Schema) (bool, error)

// SchemaElementOptions represents schema element options for the
// schema elements of a Resource.
type SchemaElementOptions map[string]*SchemaElementOption

// SetAddToObservation sets the AddToObservation for the specified key.
func (m SchemaElementOptions) SetAddToObservation(el string) {
	if m[el] == nil {
		m[el] = &SchemaElementOption{}
	}
	m[el].AddToObservation = true
}

// AddToObservation returns true if the schema element at the specified path
// should be added to the CRD type's Observation type.
//
// Deprecated: Use SchemaElementOptions.AddToObservation instead.
func (m SchemaElementOptions) AddToObservation(el string) bool {
	return m[el] != nil && m[el].AddToObservation
}

// TFListConversionPaths returns the Resource's runtime Terraform list
// conversion paths in fieldpath syntax.
func (r *Resource) TFListConversionPaths() []string {
	l := make([]string, 0, len(r.listConversionPaths))
	for k := range r.listConversionPaths {
		l = append(l, k)
	}
	return l
}

// CRDListConversionPaths returns the Resource's runtime CRD list
// conversion paths in fieldpath syntax.
func (r *Resource) CRDListConversionPaths() []string {
	l := make([]string, 0, len(r.listConversionPaths))
	for _, v := range r.listConversionPaths {
		l = append(l, v)
	}
	return l
}

// TFDynamicAttributeConversionPaths returns the Resource's runtime Terraform
// DynamicPseudoType conversion paths in TF fieldpath syntax.
func (r *Resource) TFDynamicAttributeConversionPaths() []string {
	return r.dynamicAttributeConversionPaths
}

// CRDStorageVersion returns the CRD storage version if configured. If not,
// returns the Version being generated as the default value.
func (r *Resource) CRDStorageVersion() string {
	if r.crdStorageVersion != "" {
		return r.crdStorageVersion
	}
	return r.Version
}

// SetCRDStorageVersion configures the CRD storage version for a Resource.
// If unset, the default storage version is the current Version
// being generated.
func (r *Resource) SetCRDStorageVersion(v string) {
	r.crdStorageVersion = v
}

// CRDHubVersion returns the CRD hub version if configured. If not,
// returns the Version being generated as the default value.
func (r *Resource) CRDHubVersion() string {
	if r.crdHubVersion != "" {
		return r.crdHubVersion
	}
	return r.Version
}

// SetCRDHubVersion configures the CRD API conversion hub version
// for a Resource.
// If unset, the default hub version is the current Version
// being generated.
func (r *Resource) SetCRDHubVersion(v string) {
	r.crdHubVersion = v
}

// SetServedVersions configures which API versions should be served by the API server.
// This method validates the input to prevent misconfigurations.
//
// Validation rules:
// - The current Version must be included in the served versions
// - All served versions must be either the current Version or in PreviousVersions
// - No duplicate versions are allowed
//
// If versions is nil or empty, the configuration is cleared and GetServedVersions()
// will default to serving all versions (Version + PreviousVersions).
//
// NOTE: PreviousVersions is optional in the configuration API and managed by
// provider maintainers. If you need to serve versions not listed in
// PreviousVersions, you must first add them to PreviousVersions before
// calling SetServedVersions().
//
// Example usage:
//
//	resource.Version = "v1beta2"
//	resource.PreviousVersions = []string{"v1beta1"}
//	err := resource.SetServedVersions([]string{"v1beta2", "v1beta1"})
func (r *Resource) SetServedVersions(versions []string) error {
	// Allow clearing the configuration
	if len(versions) == 0 {
		r.servedVersions = nil
		return nil
	}

	// Validate: current version must be included
	hasCurrentVersion := false
	for _, v := range versions {
		if v == r.Version {
			hasCurrentVersion = true
			break
		}
	}
	if !hasCurrentVersion {
		return errors.Errorf("served versions must include the current version %q", r.Version)
	}

	// Build a set of all known versions (current + previous)
	knownVersions := make(map[string]bool)
	knownVersions[r.Version] = true
	for _, v := range r.PreviousVersions {
		knownVersions[v] = true
	}

	// Validate: all served versions must be known, check for duplicates
	seenVersions := make(map[string]bool)
	for _, v := range versions {
		// Check for duplicates
		if seenVersions[v] {
			return errors.Errorf("duplicate version %q in served versions", v)
		}
		seenVersions[v] = true

		// Check if version is known
		if !knownVersions[v] {
			return errors.Errorf("served version %q is not in Version or PreviousVersions", v)
		}
	}

	// Validation passed, store directly
	r.servedVersions = versions
	return nil
}

// HasExplicitServedVersions returns true if ServedVersions has been explicitly
// configured via SetServedVersions(), false if it's using the default behavior
// (serving all versions).
func (r *Resource) HasExplicitServedVersions() bool {
	return len(r.servedVersions) > 0
}

// GetServedVersions returns the list of API versions that should be served
// by the API server. If ServedVersions is explicitly configured, it returns
// that list. Otherwise, it defaults to serving all versions: the current
// Version plus all PreviousVersions, maintaining backward compatibility.
//
// This method ensures that:
// - If ServedVersions is explicitly set, it's used as-is
// - If ServedVersions is empty/nil, all versions are served by default
// - The returned slice is a new slice to prevent external modifications
func (r *Resource) GetServedVersions() []string {
	if len(r.servedVersions) > 0 {
		// Return a copy to prevent external modifications
		result := make([]string, len(r.servedVersions))
		copy(result, r.servedVersions)
		return result
	}

	// Default: serve all versions (current + previous)
	allVersions := make([]string, 0, len(r.PreviousVersions)+1)
	allVersions = append(allVersions, r.Version)
	allVersions = append(allVersions, r.PreviousVersions...)
	return allVersions
}

// SetDeprecatedVersion configures deprecation metadata for a specific API version.
// This method validates the input to prevent misconfigurations.
//
// Validation rules:
// The version must be either the current Version or in PreviousVersions
// A deprecation warning message is required
// If both DeprecationRelease and PlannedRemovalRelease are provided, PlannedRemovalRelease
// must come after DeprecationRelease (basic semver ordering check)
//
// Example usage:
//
//	resource.SetDeprecatedVersion("v1beta1", VersionDeprecation{
//	    Warning: "v1beta1 is deprecated. Please migrate to v1beta2.",
//	    DeprecationRelease: "v1.5.0",
//	    PlannedRemovalRelease: "v1.7.0",
//	})
func (r *Resource) SetDeprecatedVersion(version string, deprecation VersionDeprecation) error {
	// Validate version is known
	isKnown := version == r.Version
	if !isKnown {
		for _, v := range r.PreviousVersions {
			if v == version {
				isKnown = true
				break
			}
		}
	}
	if !isKnown {
		return errors.Errorf("version %q is not in Version or PreviousVersions", version)
	}

	// Validate warning message exists
	if strings.TrimSpace(deprecation.Warning) == "" {
		return errors.Errorf("deprecation warning is required for version %q", version)
	}

	// Validate release ordering if both are provided
	if deprecation.DeprecationRelease != "" && deprecation.PlannedRemovalRelease != "" {
		// Simple string comparison works for semver format (v1.5.0 < v1.7.0)
		if deprecation.PlannedRemovalRelease <= deprecation.DeprecationRelease {
			return errors.Errorf("PlannedRemovalRelease %q must be after DeprecationRelease %q",
				deprecation.PlannedRemovalRelease, deprecation.DeprecationRelease)
		}
	}

	// Initialize map if needed
	if r.deprecatedVersions == nil {
		r.deprecatedVersions = make(map[string]VersionDeprecation)
	}

	r.deprecatedVersions[version] = deprecation
	return nil
}

// GetDeprecatedVersions returns a copy of the deprecated versions map.
// Returns an empty map if no versions are deprecated.
func (r *Resource) GetDeprecatedVersions() map[string]VersionDeprecation {
	if len(r.deprecatedVersions) == 0 {
		return make(map[string]VersionDeprecation)
	}

	// Return a copy to prevent external modifications
	result := make(map[string]VersionDeprecation, len(r.deprecatedVersions))
	for k, v := range r.deprecatedVersions {
		result[k] = v
	}
	return result
}

// IsVersionDeprecated checks if a specific version is deprecated and returns
// its deprecation metadata if so.
func (r *Resource) IsVersionDeprecated(version string) (VersionDeprecation, bool) {
	deprecation, ok := r.deprecatedVersions[version]
	return deprecation, ok
}

// AddSingletonListConversion configures the list at the specified Terraform
// field path and the specified CRD field path as an embedded object.
// crdPath is the field path expression for the CRD schema and tfPath is
// the field path expression for the Terraform schema corresponding to the
// singleton list to be converted to an embedded object.
// At runtime, upjet will convert such objects back and forth
// from/to singleton lists while communicating with the Terraform stack.
// The specified fieldpath expression must be a wildcard expression such as
// `conditions[*]` or a 0-indexed expression such as `conditions[0]`. Other
// index values are not allowed as this function deals with singleton lists.
func (r *Resource) AddSingletonListConversion(tfPath, crdPath string) {
	// SchemaElementOptions.SetEmbeddedObject does not expect the indices and
	// because we are dealing with singleton lists here, we only expect wildcards
	// or the zero-index.
	nPath := strings.ReplaceAll(tfPath, "[*]", "")
	nPath = strings.ReplaceAll(nPath, "[0]", "")
	r.SchemaElementOptions.SetEmbeddedObject(nPath)
	r.listConversionPaths[tfPath] = crdPath
}

// RemoveSingletonListConversion removes the singleton list conversion
// for the specified Terraform configuration path. Also unsets the path's
// embedding mode. The specified fieldpath expression must be a Terraform
// field path with or without the wildcard segments. Returns true if
// the path has already been registered for singleton list conversion.
func (r *Resource) RemoveSingletonListConversion(tfPath string) bool {
	nPath := strings.ReplaceAll(tfPath, "[*]", "")
	nPath = strings.ReplaceAll(nPath, "[0]", "")
	for p := range r.listConversionPaths {
		n := strings.ReplaceAll(p, "[*]", "")
		n = strings.ReplaceAll(n, "[0]", "")
		if n == nPath {
			delete(r.listConversionPaths, p)
			if r.SchemaElementOptions[n] != nil {
				r.SchemaElementOptions[n].EmbeddedObject = false
			}
			return true
		}
	}
	return false
}

// OverrideScalarFieldType allows to manually override the type for the
// generated scalar field of a Resource at the specified Terraform path.
// The path is a Terraform field path without the wildcard segments, e.g.,
// "x.y", even if "x" is a collection type.
// We only support overriding types for scalar fields as of now.
// Trying to override the type generated for a non-scalar path will result in
// an error.
func (r *Resource) OverrideScalarFieldType(path string, t types.Type) error {
	if r.TerraformResource == nil {
		return errors.Errorf("resource %q does not have a valid Terraform resource schema", r.Name)
	}
	s := GetSchema(r.TerraformResource, path)
	if s == nil {
		return errors.Errorf("path %s is not valid for the Terraform resource schema of %q", path, r.Name)
	}
	switch s.Type { //nolint:exhaustive // The default case handles the error cases (non-scalar paths) already.
	case schema.TypeBool, schema.TypeFloat, schema.TypeInt, schema.TypeString:
		r.overrideGeneratedFieldType[path] = t
	default:
		return errors.Errorf("field at path %q with Terraform type %s is not scalar, only scalar field types can be overridden", path, s.Type.String())
	}
	return nil
}

// FieldTypeOverrideConfiguration represents a configuration for a set of type
// overrides at a specific Terraform path.
type FieldTypeOverrideConfiguration struct {
	ParameterTypeOverride types.Type
}

// FieldTypeOverride returns the type override configuration for the specified
// path. The path is a Terraform field path without the wildcard segments,
// e.g., "x.y", even if "x" is a collection type.
// Note: This accessor is meant to be only used by the code generator.
func (r *Resource) FieldTypeOverride(path string) FieldTypeOverrideConfiguration {
	return FieldTypeOverrideConfiguration{
		ParameterTypeOverride: r.overrideGeneratedFieldType[path],
	}
}

// SetEmbeddedObject sets the EmbeddedObject for the specified key.
// The key is a Terraform field path without the wildcard segments.
func (m SchemaElementOptions) SetEmbeddedObject(el string) {
	if m[el] == nil {
		m[el] = &SchemaElementOption{}
	}
	m[el].EmbeddedObject = true
}

// EmbeddedObject returns true if the schema element at the specified path
// should be generated as an embedded object.
func (m SchemaElementOptions) EmbeddedObject(el string) bool {
	return m[el] != nil && m[el].EmbeddedObject
}

// SetInitProviderOverrides sets the InitProviderOverrides
// for the specified key.
// The key is a Terraform field path without the wildcard segments, like
// a.b.c.
func (m SchemaElementOptions) SetInitProviderOverrides(el string, o *InitProviderOverrides) {
	if m[el] == nil {
		m[el] = &SchemaElementOption{}
	}
	m[el].InitProviderOverrides = o
}

// TagOverrides can be used to override the generated struct tags in
// the generated InitProvider, ForProvider or Observation APIs for
// the Terraform schema element.
type TagOverrides struct {
	// TFTag can be set to override the generated tf struct tag
	// for the schema element. Tag's key cannot be overridden and if you specify
	// a key here, it will be ignored. Tag's name is only overridden
	// if you specify a non-empty name. Tag's omit policy and inline are always
	// overridden with what you specify here.
	TFTag *structtag.Value
	// JSONTag can be set to override the generated json struct tag
	// for the schema element. Tag's key cannot be overridden and if you specify
	// a key here, it will be ignored. Tag's name is only overridden
	// if you specify a non-empty name. Tag's omit policy and inline are always
	// overridden with what you specify here.
	JSONTag *structtag.Value
}

// InitProviderOverrides is a set of overrides for the generated InitProvider
// field corresponding to a Terraform schema element.
type InitProviderOverrides struct {
	// TagOverrides sets tag overrides for the generated struct tags
	// in the InitProvider API.
	TagOverrides
	// Options sets the override for the kubebuilder marker options
	// to be used for the generated InitProvider field corresponding to a
	// Terraform schema element. A kubebuilder marker option is only overridden
	// if it's not nil.
	KubebuilderOptions *kubebuilder.Options
}

// SchemaElementOption represents configuration options on a schema element.
type SchemaElementOption struct {
	// AddToObservation is set to true if the field represented by
	// a schema element is to be added to the generated CRD type's
	// Observation type.
	AddToObservation bool
	// EmbeddedObject  is set to true if the field represented by
	// a schema element is to be embedded into its parent instead of being
	// generated as a single element list.
	EmbeddedObject bool
	// InitProviderOverrides is set to override the generated InitProvider field
	// corresponding to a schema element.
	InitProviderOverrides *InitProviderOverrides
}
