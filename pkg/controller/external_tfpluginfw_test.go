// SPDX-FileCopyrightText: 2024 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	xpmeta "github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/pkg/errors"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/upjet/v2/pkg/config"
	upresource "github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource/fake"
	"github.com/crossplane/upjet/v2/pkg/terraform"
)

func newBaseObject() fake.Terraformed {
	return fake.Terraformed{
		Parameterizable: fake.Parameterizable{
			Parameters: map[string]any{
				"name": "example",
				"map": map[string]any{
					"key": "value",
				},
				"list": []any{"elem1", "elem2"},
			},
		},
		Observable: fake.Observable{
			Observation: map[string]any{},
		},
	}
}

func newBaseSchema() rschema.Schema {
	return rschema.Schema{
		Attributes: map[string]rschema.Attribute{
			"name": rschema.StringAttribute{
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"id": rschema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"map": rschema.MapAttribute{
				Required:    true,
				ElementType: types.StringType,
			},
			"list": rschema.ListAttribute{
				Required:    true,
				ElementType: types.StringType,
			},
		},
	}
}

func newMockBaseTPFResource() *mockTPFResource {
	return &mockTPFResource{
		SchemaMethod: func(ctx context.Context, request resource.SchemaRequest, response *resource.SchemaResponse) {
			response.Schema = newBaseSchema()
		},
		ReadMethod: func(ctx context.Context, request resource.ReadRequest, response *resource.ReadResponse) {
			response.State = tfsdk.State{
				Raw:    tftypes.Value{},
				Schema: nil,
			}
		},
	}
}

func newBaseUpjetConfig() *config.Resource {
	return &config.Resource{
		TerraformPluginFrameworkResource: newMockBaseTPFResource(),
		ExternalName:                     config.IdentifierFromProvider,
		Sensitive: config.Sensitive{AdditionalConnectionDetailsFn: func(attr map[string]any) (map[string][]byte, error) {
			return nil, nil
		}},
	}
}

type testConfiguration struct {
	r               resource.Resource
	cfg             *config.Resource
	obj             fake.Terraformed
	params          map[string]any
	currentStateMap map[string]any
	plannedStateMap map[string]any
	newStateMap     map[string]any

	readErr   error
	readDiags []*tfprotov6.Diagnostic

	applyErr   error
	applyDiags []*tfprotov6.Diagnostic

	planErr             error
	planDiags           []*tfprotov6.Diagnostic
	planRequiresReplace []*tftypes.AttributePath

	// Identity fields for response mocking
	readNewIdentity     *tfprotov6.ResourceIdentityData
	planPlannedIdentity *tfprotov6.ResourceIdentityData
	applyNewIdentity    *tfprotov6.ResourceIdentityData

	// Private state fields for response mocking
	readPrivate        []byte
	planPlannedPrivate []byte
	applyPrivate       []byte

	// kube is the client the external client persists the private state with
	kube client.Client

	// Capture fields for verifying identity in requests
	capturedReadRequest  **tfprotov6.ReadResourceRequest
	capturedPlanRequest  **tfprotov6.PlanResourceChangeRequest
	capturedApplyRequest **tfprotov6.ApplyResourceChangeRequest
}

func prepareTPFExternalWithTestConfig(testConfig testConfiguration) *terraformPluginFrameworkExternalClient {
	testConfig.cfg.TerraformPluginFrameworkResource = testConfig.r
	schemaResp := &resource.SchemaResponse{}
	testConfig.r.Schema(context.TODO(), resource.SchemaRequest{}, schemaResp)
	tfValueType := schemaResp.Schema.Type().TerraformType(context.TODO())

	currentStateVal, err := protov6DynamicValueFromMap(testConfig.currentStateMap, tfValueType)
	if err != nil {
		panic("cannot prepare TPF")
	}
	plannedStateVal, err := protov6DynamicValueFromMap(testConfig.plannedStateMap, tfValueType)
	if err != nil {
		panic("cannot prepare TPF")
	}
	newStateAfterApplyVal, err := protov6DynamicValueFromMap(testConfig.newStateMap, tfValueType)
	if err != nil {
		panic("cannot prepare TPF")
	}
	return &terraformPluginFrameworkExternalClient{
		ts: terraform.Setup{
			FrameworkProvider: &mockTPFProvider{},
		},
		config: testConfig.cfg,
		logger: logTest,
		// metricRecorder:             nil,
		opTracker: NewAsyncTracker(),
		resource:  testConfig.r,
		server: &mockTPFProviderServer{
			ReadResourceFn: func(ctx context.Context, request *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
				if testConfig.capturedReadRequest != nil {
					*testConfig.capturedReadRequest = request
				}
				return &tfprotov6.ReadResourceResponse{
					NewState:    currentStateVal,
					NewIdentity: testConfig.readNewIdentity,
					Private:     testConfig.readPrivate,
					Diagnostics: testConfig.readDiags,
				}, testConfig.readErr
			},
			PlanResourceChangeFn: func(ctx context.Context, request *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
				if testConfig.capturedPlanRequest != nil {
					*testConfig.capturedPlanRequest = request
				}
				return &tfprotov6.PlanResourceChangeResponse{
					PlannedState:    plannedStateVal,
					PlannedIdentity: testConfig.planPlannedIdentity,
					PlannedPrivate:  testConfig.planPlannedPrivate,
					RequiresReplace: testConfig.planRequiresReplace,
					Diagnostics:     testConfig.planDiags,
				}, testConfig.planErr
			},
			ApplyResourceChangeFn: func(ctx context.Context, request *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
				if testConfig.capturedApplyRequest != nil {
					*testConfig.capturedApplyRequest = request
				}
				return &tfprotov6.ApplyResourceChangeResponse{
					NewState:    newStateAfterApplyVal,
					NewIdentity: testConfig.applyNewIdentity,
					Private:     testConfig.applyPrivate,
					Diagnostics: testConfig.applyDiags,
				}, testConfig.applyErr
			},
		},
		params:                     testConfig.params,
		planResponse:               &tfprotov6.PlanResourceChangeResponse{PlannedState: plannedStateVal},
		resourceSchema:             schemaResp.Schema,
		resourceValueTerraformType: tfValueType,
		kube:                       testConfig.kube,
	}
}

func TestTPFConnect(t *testing.T) {
	type args struct {
		setupFn terraform.SetupFn
		cfg     *config.Resource
		ots     *OperationTrackerStore
		obj     fake.Terraformed
	}
	type want struct {
		err error
	}
	cases := map[string]struct {
		args
		want
	}{
		"Successful": {
			args: args{
				setupFn: func(_ context.Context, _ client.Client, _ xpresource.Managed) (terraform.Setup, error) {
					return terraform.Setup{
						FrameworkProvider: &mockTPFProvider{},
					}, nil
				},
				cfg: newBaseUpjetConfig(),
				obj: newBaseObject(),
				ots: ots,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := NewTerraformPluginFrameworkConnector(nil, tc.args.setupFn, tc.args.cfg, tc.args.ots, WithTerraformPluginFrameworkLogger(logTest))
			_, err := c.Connect(context.TODO(), &tc.args.obj)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nConnect(...): -want error, +got error:\n", diff)
			}
		})
	}
}

func TestTPFObserve(t *testing.T) {
	type want struct {
		obs managed.ExternalObservation
		err error
	}
	cases := map[string]struct {
		testConfiguration
		want
	}{
		"NotExists": {
			testConfiguration: testConfiguration{
				r:               newMockBaseTPFResource(),
				cfg:             newBaseUpjetConfig(),
				obj:             obj,
				currentStateMap: nil,
				plannedStateMap: map[string]any{
					"name": "example",
				},
				params: map[string]any{
					"name": "example",
				},
			},
			want: want{
				obs: managed.ExternalObservation{
					ResourceExists:          false,
					ResourceUpToDate:        false,
					ResourceLateInitialized: false,
					ConnectionDetails:       nil,
					Diff:                    "",
				},
			},
		},

		"UpToDate": {
			testConfiguration: testConfiguration{
				r:   newMockBaseTPFResource(),
				cfg: newBaseUpjetConfig(),
				obj: newBaseObject(),
				params: map[string]any{
					"id":   "example-id",
					"name": "example",
				},
				currentStateMap: map[string]any{
					"id":   "example-id",
					"name": "example",
				},
				plannedStateMap: map[string]any{
					"id":   "example-id",
					"name": "example",
				},
			},
			want: want{
				obs: managed.ExternalObservation{
					ResourceExists:          true,
					ResourceUpToDate:        true,
					ResourceLateInitialized: true,
					ConnectionDetails:       nil,
					Diff:                    "",
				},
			},
		},

		"LateInitialize": {
			testConfiguration: testConfiguration{
				r:   newMockBaseTPFResource(),
				cfg: newBaseUpjetConfig(),
				obj: fake.Terraformed{
					Parameterizable: fake.Parameterizable{
						Parameters: map[string]any{
							"name": "example",
							"map": map[string]any{
								"key": "value",
							},
							"list": []any{"elem1", "elem2"},
						},
						InitParameters: map[string]any{
							"list": []any{"elem1", "elem2", "elem3"},
						},
					},
					Observable: fake.Observable{
						Observation: map[string]any{},
					},
				},
				params: map[string]any{
					"id": "example-id",
				},
				currentStateMap: map[string]any{
					"id":   "example-id",
					"name": "example2",
				},
				plannedStateMap: map[string]any{
					"id":   "example-id",
					"name": "example2",
				},
			},
			want: want{
				obs: managed.ExternalObservation{
					ResourceExists:          true,
					ResourceUpToDate:        true,
					ResourceLateInitialized: true,
					ConnectionDetails:       nil,
					Diff:                    "",
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tpfExternal := prepareTPFExternalWithTestConfig(tc.testConfiguration)
			observation, err := tpfExternal.Observe(context.TODO(), &tc.testConfiguration.obj)
			if diff := cmp.Diff(tc.want.obs, observation); diff != "" {
				t.Errorf("\n%s\nObserve(...): -want observation, +got observation:\n", diff)
			}
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nConnect(...): -want error, +got error:\n", diff)
			}
		})
	}
}

func TestTPFCreate(t *testing.T) {
	type want struct {
		err error
	}
	cases := map[string]struct {
		testConfiguration
		want
	}{
		"Successful": {
			testConfiguration: testConfiguration{
				r:               newMockBaseTPFResource(),
				cfg:             newBaseUpjetConfig(),
				obj:             obj,
				currentStateMap: nil,
				plannedStateMap: map[string]any{
					"name": "example",
				},
				params: map[string]any{
					"name": "example",
				},
				newStateMap: map[string]any{
					"name": "example",
					"id":   "example-id",
				},
			},
		},
		"EmptyStateAfterCreation": {
			testConfiguration: testConfiguration{
				r:               newMockBaseTPFResource(),
				cfg:             newBaseUpjetConfig(),
				obj:             obj,
				currentStateMap: nil,
				plannedStateMap: map[string]any{
					"name": "example",
				},
				params: map[string]any{
					"name": "example",
				},
				newStateMap: nil,
			},
			want: want{
				err: errors.New("new state is empty after creation"),
			},
		},
		"ApplyWithError": {
			testConfiguration: testConfiguration{
				r:               newMockBaseTPFResource(),
				cfg:             newBaseUpjetConfig(),
				obj:             obj,
				currentStateMap: nil,
				plannedStateMap: map[string]any{
					"name": "example",
				},
				params: map[string]any{
					"name": "example",
				},
				newStateMap: nil,
				applyErr:    errors.New("foo error"),
			},
			want: want{
				err: errors.Wrap(errors.New("foo error"), "cannot create resource"),
			},
		},
		"ApplyWithDiags": {
			testConfiguration: testConfiguration{
				r:               newMockBaseTPFResource(),
				cfg:             newBaseUpjetConfig(),
				obj:             obj,
				currentStateMap: nil,
				plannedStateMap: map[string]any{
					"name": "example",
				},
				params: map[string]any{
					"name": "example",
				},
				newStateMap: nil,
				applyDiags: []*tfprotov6.Diagnostic{
					{
						Severity: tfprotov6.DiagnosticSeverityError,
						Summary:  "foo summary",
						Detail:   "foo detail",
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.New("foo summary: foo detail"), "resource creation call returned error diags"),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tpfExternal := prepareTPFExternalWithTestConfig(tc.testConfiguration)
			_, err := tpfExternal.Create(context.TODO(), &tc.testConfiguration.obj)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nConnect(...): -want error, +got error:\n", diff)
			}
		})
	}
}

func TestTPFUpdate(t *testing.T) {
	type want struct {
		err error
	}
	cases := map[string]struct {
		testConfiguration
		want
	}{
		"Successful": {
			testConfiguration: testConfiguration{
				r:   newMockBaseTPFResource(),
				cfg: newBaseUpjetConfig(),
				obj: newBaseObject(),
				currentStateMap: map[string]any{
					"name": "example",
					"id":   "example-id",
				},
				plannedStateMap: map[string]any{
					"name": "example-updated",
					"id":   "example-id",
				},
				params: map[string]any{
					"name": "example-updated",
				},
				newStateMap: map[string]any{
					"name": "example-updated",
					"id":   "example-id",
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tpfExternal := prepareTPFExternalWithTestConfig(tc.testConfiguration)
			_, err := tpfExternal.Update(context.TODO(), &tc.testConfiguration.obj)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nConnect(...): -want error, +got error:\n", diff)
			}
		})
	}
}

func TestTPFDelete(t *testing.T) {

	type want struct {
		err error
	}
	cases := map[string]struct {
		testConfiguration
		want
	}{
		"Successful": {
			testConfiguration: testConfiguration{
				r:   newMockBaseTPFResource(),
				cfg: newBaseUpjetConfig(),
				obj: newBaseObject(),
				currentStateMap: map[string]any{
					"name": "example",
					"id":   "example-id",
				},
				plannedStateMap: nil,
				params: map[string]any{
					"name": "example",
				},
				newStateMap: nil,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tpfExternal := prepareTPFExternalWithTestConfig(tc.testConfiguration)
			_, err := tpfExternal.Delete(context.TODO(), &tc.testConfiguration.obj)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nConnect(...): -want error, +got error:\n", diff)
			}
		})
	}
}

// newTestIdentityData creates a *tfprotov6.ResourceIdentityData for testing.
func newTestIdentityData(id string) *tfprotov6.ResourceIdentityData {
	identityType := tftypes.Object{
		AttributeTypes: map[string]tftypes.Type{
			"id": tftypes.String,
		},
	}
	identityVal := tftypes.NewValue(identityType, map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, id),
	})
	dv, err := tfprotov6.NewDynamicValue(identityType, identityVal)
	if err != nil {
		panic("cannot create test identity data: " + err.Error())
	}
	return &tfprotov6.ResourceIdentityData{
		IdentityData: &dv,
	}
}

func TestTPFObserveIdentityPropagation(t *testing.T) {
	t.Run("ObservePassesCurrentIdentityAndStoresNewIdentity", func(t *testing.T) {
		existingIdentity := newTestIdentityData("existing-id")
		newIdentity := newTestIdentityData("refreshed-id")

		var capturedReadReq *tfprotov6.ReadResourceRequest
		tc := testConfiguration{
			r:   newMockTPFResourceWithIdentity(),
			cfg: newBaseUpjetConfig(),
			obj: newBaseObject(),
			params: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			currentStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			plannedStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			readNewIdentity:     newIdentity,
			capturedReadRequest: &capturedReadReq,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Pre-set identity on the tracker to verify it's passed in the request
		tpfExternal.opTracker.SetFrameworkIdentity(existingIdentity)

		_, err := tpfExternal.Observe(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Observe returned unexpected error: %v", err)
		}
		// Verify CurrentIdentity was passed in the read request
		if capturedReadReq == nil {
			t.Fatal("ReadResource was not called")
		}
		if capturedReadReq.CurrentIdentity != existingIdentity {
			t.Error("ReadResourceRequest.CurrentIdentity was not set to the tracker's identity")
		}
		// Verify NewIdentity from response was stored in the tracker
		storedIdentity := tpfExternal.opTracker.GetFrameworkIdentity()
		if storedIdentity != newIdentity {
			t.Error("NewIdentity from ReadResourceResponse was not stored in the tracker")
		}
	})

	t.Run("ObserveHandlesNilIdentity", func(t *testing.T) {
		var capturedReadReq *tfprotov6.ReadResourceRequest
		tc := testConfiguration{
			r:   newMockTPFResourceWithIdentity(),
			cfg: newBaseUpjetConfig(),
			obj: newBaseObject(),
			params: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			currentStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			plannedStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			readNewIdentity:     nil,
			capturedReadRequest: &capturedReadReq,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)

		_, err := tpfExternal.Observe(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Observe returned unexpected error: %v", err)
		}
		// With no pre-set identity, request should have nil CurrentIdentity
		if capturedReadReq.CurrentIdentity != nil {
			t.Error("ReadResourceRequest.CurrentIdentity should be nil when tracker has no identity")
		}
		// With nil identity in response, tracker should store nil
		if tpfExternal.opTracker.GetFrameworkIdentity() != nil {
			t.Error("Tracker identity should be nil when response has no identity")
		}
	})

	t.Run("ObserveClearsIdentityWhenResourceNotFound", func(t *testing.T) {
		// Regression test for the placeholder-identifier case: on the initial
		// Observe the resource does not exist (nil state), but the provider may
		// still return a non-empty identity carrying the placeholder id.
		// Persisting it caused subsequent reconciles to detect a superfluous
		// identity change and fail the read. The identity must be discarded for
		// not-found observations.
		placeholderIdentity := newTestIdentityData("placeholder-id")

		tc := testConfiguration{
			r:               newMockTPFResourceWithIdentity(),
			cfg:             newBaseUpjetConfig(),
			obj:             obj,
			currentStateMap: nil,
			plannedStateMap: map[string]any{
				"name": "example",
			},
			params: map[string]any{
				"name": "example",
			},
			// provider returns an identity even though the resource is absent
			readNewIdentity: placeholderIdentity,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Pre-set a stale identity on the tracker as well.
		tpfExternal.opTracker.SetFrameworkIdentity(placeholderIdentity)

		obs, err := tpfExternal.Observe(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Observe returned unexpected error: %v", err)
		}
		if obs.ResourceExists {
			t.Fatal("resource should not exist for this observation")
		}
		if tpfExternal.opTracker.GetFrameworkIdentity() != nil {
			t.Error("tracker identity should be cleared when the resource is not found")
		}
	})
}

func TestTPFCreateIdentityPropagation(t *testing.T) {
	t.Run("CreatePassesPlannedIdentityAndStoresNewIdentity", func(t *testing.T) {
		plannedIdentity := newTestIdentityData("planned-id")
		newIdentity := newTestIdentityData("created-id")

		var capturedApplyReq *tfprotov6.ApplyResourceChangeRequest
		tc := testConfiguration{
			r:               newMockTPFResourceWithIdentity(),
			cfg:             newBaseUpjetConfig(),
			obj:             obj,
			currentStateMap: nil,
			plannedStateMap: map[string]any{
				"name": "example",
			},
			params: map[string]any{
				"name": "example",
			},
			newStateMap: map[string]any{
				"name": "example",
				"id":   "example-id",
			},
			planPlannedIdentity:  plannedIdentity,
			applyNewIdentity:     newIdentity,
			capturedApplyRequest: &capturedApplyReq,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Pre-set plannedIdentity as it would be after a Plan call
		tpfExternal.plannedIdentity = plannedIdentity

		_, err := tpfExternal.Create(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Create returned unexpected error: %v", err)
		}
		if capturedApplyReq == nil {
			t.Fatal("ApplyResourceChange was not called")
		}
		if capturedApplyReq.PlannedIdentity != plannedIdentity {
			t.Error("ApplyResourceChangeRequest.PlannedIdentity was not set to the planned identity")
		}
		storedIdentity := tpfExternal.opTracker.GetFrameworkIdentity()
		if storedIdentity != newIdentity {
			t.Error("NewIdentity from ApplyResourceChangeResponse was not stored in the tracker")
		}
	})

	t.Run("CreateDoesNotStoreIdentityOnDiagError", func(t *testing.T) {
		// Regression test for
		// https://github.com/crossplane-contrib/provider-upjet-aws/issues/2135
		// On a partial-create error, the returned TF identity might be
		// partial/garbage. Storing it caused a subsequent Observe (which
		// recovers a valid identity from state) to detect a superfluous
		// garbage->valid identity change and fail. The identity must NOT be
		// stored here; it is rehydrated from state on later reconciles.
		partialIdentity := newTestIdentityData("partial-id")

		tc := testConfiguration{
			r:               newMockTPFResourceWithIdentity(),
			cfg:             newBaseUpjetConfig(),
			obj:             obj,
			currentStateMap: nil,
			plannedStateMap: map[string]any{
				"name": "example",
			},
			params: map[string]any{
				"name": "example",
			},
			newStateMap: nil,
			applyDiags: []*tfprotov6.Diagnostic{
				{
					Severity: tfprotov6.DiagnosticSeverityError,
					Summary:  "partial failure",
					Detail:   "resource partially created",
				},
			},
			applyNewIdentity: partialIdentity,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)

		_, err := tpfExternal.Create(context.TODO(), &tc.obj)
		if err == nil {
			t.Fatal("Create should have returned an error on diag error")
		}
		// Identity must NOT be stored on the error path.
		if storedIdentity := tpfExternal.opTracker.GetFrameworkIdentity(); storedIdentity != nil {
			t.Error("NewIdentity should not be stored in tracker when apply returns error diags")
		}
		// The (partial) state, however, is still preserved so the external
		// resource can be tracked on subsequent reconciles.
		if !tpfExternal.opTracker.HasFrameworkTFState() {
			t.Error("partial framework state should be preserved when apply returns error diags")
		}
	})
}

func TestTPFUpdateIdentityPropagation(t *testing.T) {
	t.Run("UpdatePassesPlannedIdentityAndStoresNewIdentity", func(t *testing.T) {
		plannedIdentity := newTestIdentityData("planned-id")
		newIdentity := newTestIdentityData("updated-id")

		var capturedApplyReq *tfprotov6.ApplyResourceChangeRequest
		tc := testConfiguration{
			r:   newMockTPFResourceWithIdentity(),
			cfg: newBaseUpjetConfig(),
			obj: newBaseObject(),
			currentStateMap: map[string]any{
				"name": "example",
				"id":   "example-id",
			},
			plannedStateMap: map[string]any{
				"name": "example-updated",
				"id":   "example-id",
			},
			params: map[string]any{
				"name": "example-updated",
			},
			newStateMap: map[string]any{
				"name": "example-updated",
				"id":   "example-id",
			},
			planPlannedIdentity:  plannedIdentity,
			applyNewIdentity:     newIdentity,
			capturedApplyRequest: &capturedApplyReq,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Pre-set plannedIdentity as it would be after a Plan call
		tpfExternal.plannedIdentity = plannedIdentity

		_, err := tpfExternal.Update(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Update returned unexpected error: %v", err)
		}
		if capturedApplyReq == nil {
			t.Fatal("ApplyResourceChange was not called")
		}
		if capturedApplyReq.PlannedIdentity != plannedIdentity {
			t.Error("ApplyResourceChangeRequest.PlannedIdentity was not set to the planned identity")
		}
		storedIdentity := tpfExternal.opTracker.GetFrameworkIdentity()
		if storedIdentity != newIdentity {
			t.Error("NewIdentity from ApplyResourceChangeResponse was not stored in the tracker")
		}
	})
}

func TestTPFDeleteIdentityPropagation(t *testing.T) {
	t.Run("DeleteSendsNilPlannedIdentityAndStoresNewIdentity", func(t *testing.T) {
		plannedIdentity := newTestIdentityData("planned-id")

		var capturedApplyReq *tfprotov6.ApplyResourceChangeRequest
		tc := testConfiguration{
			r:   newMockTPFResourceWithIdentity(),
			cfg: newBaseUpjetConfig(),
			obj: newBaseObject(),
			currentStateMap: map[string]any{
				"name": "example",
				"id":   "example-id",
			},
			plannedStateMap: nil,
			params: map[string]any{
				"name": "example",
			},
			newStateMap:          nil,
			applyNewIdentity:     nil,
			capturedApplyRequest: &capturedApplyReq,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Pre-set plannedIdentity to simulate state after a prior Observe/Plan
		// call. Delete should NOT forward this stale update-plan identity.
		tpfExternal.plannedIdentity = plannedIdentity

		_, err := tpfExternal.Delete(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Delete returned unexpected error: %v", err)
		}
		if capturedApplyReq == nil {
			t.Fatal("ApplyResourceChange was not called")
		}
		// PlannedIdentity must be nil for delete: the planned state is null
		// (resource is going away) so there is no meaningful planned identity.
		if capturedApplyReq.PlannedIdentity != nil {
			t.Error("ApplyResourceChangeRequest.PlannedIdentity should be nil for delete operations")
		}
		// After delete, identity from response (nil) should be stored
		storedIdentity := tpfExternal.opTracker.GetFrameworkIdentity()
		if storedIdentity != nil {
			t.Error("Tracker identity should be nil after delete with nil response identity")
		}
	})
}

func TestHasMissingResourceIdentityDiagnostic(t *testing.T) {
	cases := map[string]struct {
		diags []*tfprotov6.Diagnostic
		want  bool
	}{
		"NilDiags": {
			diags: nil,
			want:  false,
		},
		"EmptyDiags": {
			diags: []*tfprotov6.Diagnostic{},
			want:  false,
		},
		"UnrelatedError": {
			diags: []*tfprotov6.Diagnostic{
				{Severity: tfprotov6.DiagnosticSeverityError, Summary: "Some other error"},
			},
			want: false,
		},
		"WarningNotError": {
			diags: []*tfprotov6.Diagnostic{
				{Severity: tfprotov6.DiagnosticSeverityWarning, Summary: diagSummaryMissingResourceIdentity},
			},
			want: false,
		},
		"MatchingDiagnostic": {
			diags: []*tfprotov6.Diagnostic{
				{Severity: tfprotov6.DiagnosticSeverityError, Summary: diagSummaryMissingResourceIdentity},
			},
			want: true,
		},
		"MatchingAmongMultiple": {
			diags: []*tfprotov6.Diagnostic{
				{Severity: tfprotov6.DiagnosticSeverityWarning, Summary: "some warning"},
				{Severity: tfprotov6.DiagnosticSeverityError, Summary: diagSummaryMissingResourceIdentity},
			},
			want: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := hasMissingResourceIdentityDiagnostic(tc.diags)
			if got != tc.want {
				t.Errorf("hasMissingResourceIdentityDiagnostic() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTPFObserveMissingIdentityTreatedAsNotFound(t *testing.T) {
	tc := testConfiguration{
		r:   newMockTPFResourceWithIdentity(),
		cfg: newBaseUpjetConfig(),
		obj: newBaseObject(),
		params: map[string]any{
			"name": "example",
		},
		currentStateMap: map[string]any{
			"id":   "example-id",
			"name": "example",
		},
		plannedStateMap: map[string]any{
			"name": "example",
		},
		readDiags: []*tfprotov6.Diagnostic{
			{Severity: tfprotov6.DiagnosticSeverityError, Summary: diagSummaryMissingResourceIdentity},
		},
	}

	tpfExternal := prepareTPFExternalWithTestConfig(tc)
	obs, err := tpfExternal.Observe(context.TODO(), &tc.obj)
	if err != nil {
		t.Fatalf("Observe returned unexpected error: %v", err)
	}
	if obs.ResourceExists {
		t.Error("Expected ResourceExists to be false when Missing Resource Identity diagnostic is returned")
	}
	storedIdentity := tpfExternal.opTracker.GetFrameworkIdentity()
	if storedIdentity != nil {
		t.Error("Expected tracker identity to be nil after Missing Resource Identity diagnostic")
	}
}

// TestTPFPlanIdentityPropagation tests identity propagation through
// getDiffPlanResponse, which is unexported and invoked internally by Observe.
func TestTPFPlanIdentityPropagation(t *testing.T) {
	t.Run("ObserveRehydratesIdentityBeforePlan", func(t *testing.T) {
		refreshedIdentity := newTestIdentityData("refreshed-id")
		plannedIdentity := newTestIdentityData("planned-id")

		var capturedReadReq *tfprotov6.ReadResourceRequest
		var capturedPlanReq *tfprotov6.PlanResourceChangeRequest
		tc := testConfiguration{
			r:   newMockTPFResourceWithIdentity(),
			cfg: newBaseUpjetConfig(),
			obj: newBaseObject(),
			params: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			currentStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			plannedStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			readNewIdentity:     refreshedIdentity,
			planPlannedIdentity: plannedIdentity,
			capturedReadRequest: &capturedReadReq,
			capturedPlanRequest: &capturedPlanReq,
		}

		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Do NOT pre-set identity on the tracker — simulates a restart
		_, err := tpfExternal.Observe(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Observe returned unexpected error: %v", err)
		}
		if capturedReadReq == nil {
			t.Fatal("ReadResource was not called")
		}
		if capturedReadReq.CurrentIdentity != nil {
			t.Fatal("ReadResourceRequest.CurrentIdentity should be nil during rehydration")
		}
		if capturedPlanReq == nil {
			t.Fatal("PlanResourceChange was not called")
		}
		if diff := cmp.Diff(refreshedIdentity, capturedPlanReq.PriorIdentity); diff != "" {
			t.Fatalf("PlanResourceChangeRequest.PriorIdentity mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("PlanPassesPriorIdentityAndCapturesPlannedIdentity", func(t *testing.T) {
		existingIdentity := newTestIdentityData("existing-id")
		plannedIdentity := newTestIdentityData("planned-id")

		var capturedPlanReq *tfprotov6.PlanResourceChangeRequest
		tc := testConfiguration{
			r:   newMockTPFResourceWithIdentity(),
			cfg: newBaseUpjetConfig(),
			obj: newBaseObject(),
			params: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			currentStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			plannedStateMap: map[string]any{
				"id":   "example-id",
				"name": "example",
			},
			readNewIdentity:     existingIdentity,
			planPlannedIdentity: plannedIdentity,
			capturedPlanRequest: &capturedPlanReq,
		}
		tpfExternal := prepareTPFExternalWithTestConfig(tc)
		// Pre-set identity on the tracker to verify it's passed as PriorIdentity
		tpfExternal.opTracker.SetFrameworkIdentity(existingIdentity)

		// Observe triggers getDiffPlanResponse internally
		_, err := tpfExternal.Observe(context.TODO(), &tc.obj)
		if err != nil {
			t.Fatalf("Observe returned unexpected error: %v", err)
		}
		if capturedPlanReq == nil {
			t.Fatal("PlanResourceChange was not called")
		}
		if capturedPlanReq.PriorIdentity != existingIdentity {
			t.Error("PlanResourceChangeRequest.PriorIdentity was not set to the tracker's identity")
		}
		// Verify planned identity was captured on the client
		if tpfExternal.plannedIdentity != plannedIdentity {
			t.Error("PlannedIdentity from PlanResourceChangeResponse was not stored on the client")
		}
	})
}

// Mocks

var _ resource.Resource = &mockTPFResource{}
var _ tfprotov6.ProviderServer = &mockTPFProviderServer{}
var _ provider.Provider = &mockTPFProvider{}

type mockTPFProviderServer struct {
	GetMetadataFn          func(ctx context.Context, request *tfprotov6.GetMetadataRequest) (*tfprotov6.GetMetadataResponse, error)
	GetProviderSchemaFn    func(ctx context.Context, request *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error)
	ConfigureProviderFn    func(ctx context.Context, request *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error)
	StopProviderFn         func(ctx context.Context, request *tfprotov6.StopProviderRequest) (*tfprotov6.StopProviderResponse, error)
	UpgradeResourceStateFn func(ctx context.Context, request *tfprotov6.UpgradeResourceStateRequest) (*tfprotov6.UpgradeResourceStateResponse, error)
	ReadResourceFn         func(ctx context.Context, request *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error)
	PlanResourceChangeFn   func(ctx context.Context, request *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error)
	ApplyResourceChangeFn  func(ctx context.Context, request *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error)
	ImportResourceStateFn  func(ctx context.Context, request *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error)
	ReadDataSourceFn       func(ctx context.Context, request *tfprotov6.ReadDataSourceRequest) (*tfprotov6.ReadDataSourceResponse, error)
}

func (m *mockTPFProviderServer) ValidateProviderConfig(ctx context.Context, request *tfprotov6.ValidateProviderConfigRequest) (*tfprotov6.ValidateProviderConfigResponse, error) {
	panic("implement me")
}

func (m *mockTPFProviderServer) ValidateResourceConfig(ctx context.Context, request *tfprotov6.ValidateResourceConfigRequest) (*tfprotov6.ValidateResourceConfigResponse, error) {
	panic("implement me")
}

func (m *mockTPFProviderServer) ValidateDataResourceConfig(ctx context.Context, request *tfprotov6.ValidateDataResourceConfigRequest) (*tfprotov6.ValidateDataResourceConfigResponse, error) {
	panic("implement me")
}

func (m *mockTPFProviderServer) UpgradeResourceIdentity(_ context.Context, _ *tfprotov6.UpgradeResourceIdentityRequest) (*tfprotov6.UpgradeResourceIdentityResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) GetResourceIdentitySchemas(_ context.Context, _ *tfprotov6.GetResourceIdentitySchemasRequest) (*tfprotov6.GetResourceIdentitySchemasResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) MoveResourceState(_ context.Context, _ *tfprotov6.MoveResourceStateRequest) (*tfprotov6.MoveResourceStateResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) CallFunction(_ context.Context, _ *tfprotov6.CallFunctionRequest) (*tfprotov6.CallFunctionResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) GetFunctions(_ context.Context, _ *tfprotov6.GetFunctionsRequest) (*tfprotov6.GetFunctionsResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) ValidateEphemeralResourceConfig(_ context.Context, _ *tfprotov6.ValidateEphemeralResourceConfigRequest) (*tfprotov6.ValidateEphemeralResourceConfigResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) OpenEphemeralResource(_ context.Context, _ *tfprotov6.OpenEphemeralResourceRequest) (*tfprotov6.OpenEphemeralResourceResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) RenewEphemeralResource(_ context.Context, _ *tfprotov6.RenewEphemeralResourceRequest) (*tfprotov6.RenewEphemeralResourceResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) CloseEphemeralResource(_ context.Context, _ *tfprotov6.CloseEphemeralResourceRequest) (*tfprotov6.CloseEphemeralResourceResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) GetMetadata(_ context.Context, _ *tfprotov6.GetMetadataRequest) (*tfprotov6.GetMetadataResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) GetProviderSchema(_ context.Context, _ *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) ConfigureProvider(_ context.Context, _ *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) StopProvider(_ context.Context, _ *tfprotov6.StopProviderRequest) (*tfprotov6.StopProviderResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) UpgradeResourceState(_ context.Context, _ *tfprotov6.UpgradeResourceStateRequest) (*tfprotov6.UpgradeResourceStateResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) ReadResource(ctx context.Context, request *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	if m.ReadResourceFn == nil {
		return nil, nil
	}
	return m.ReadResourceFn(ctx, request)
}

func (m *mockTPFProviderServer) PlanResourceChange(ctx context.Context, request *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	if m.PlanResourceChangeFn == nil {
		return nil, nil
	}
	return m.PlanResourceChangeFn(ctx, request)
}

func (m *mockTPFProviderServer) ApplyResourceChange(ctx context.Context, request *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	if m.ApplyResourceChangeFn == nil {
		return nil, nil
	}
	return m.ApplyResourceChangeFn(ctx, request)
}

func (m *mockTPFProviderServer) ImportResourceState(_ context.Context, _ *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error) {
	// TODO implement me
	panic("implement me")
}

func (m *mockTPFProviderServer) ReadDataSource(_ context.Context, _ *tfprotov6.ReadDataSourceRequest) (*tfprotov6.ReadDataSourceResponse, error) {
	// TODO implement me
	panic("implement me")
}

type mockTPFProvider struct {
	// Provider interface methods
	MetadataMethod    func(context.Context, provider.MetadataRequest, *provider.MetadataResponse)
	ConfigureMethod   func(context.Context, provider.ConfigureRequest, *provider.ConfigureResponse)
	SchemaMethod      func(context.Context, provider.SchemaRequest, *provider.SchemaResponse)
	DataSourcesMethod func(context.Context) []func() datasource.DataSource
	ResourcesMethod   func(context.Context) []func() resource.Resource
}

// Configure satisfies the provider.Provider interface.
func (p *mockTPFProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	if p == nil || p.ConfigureMethod == nil {
		return
	}

	p.ConfigureMethod(ctx, req, resp)
}

// DataSources satisfies the provider.Provider interface.
func (p *mockTPFProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	if p == nil || p.DataSourcesMethod == nil {
		return nil
	}

	return p.DataSourcesMethod(ctx)
}

// Metadata satisfies the provider.Provider interface.
func (p *mockTPFProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	if p == nil || p.MetadataMethod == nil {
		return
	}

	p.MetadataMethod(ctx, req, resp)
}

// Schema satisfies the provider.Provider interface.
func (p *mockTPFProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	if p == nil || p.SchemaMethod == nil {
		return
	}

	p.SchemaMethod(ctx, req, resp)
}

// Resources satisfies the provider.Provider interface.
func (p *mockTPFProvider) Resources(ctx context.Context) []func() resource.Resource {
	if p == nil || p.ResourcesMethod == nil {
		return nil
	}

	return p.ResourcesMethod(ctx)
}

type mockTPFResource struct {
	// Resource interface methods
	MetadataMethod func(context.Context, resource.MetadataRequest, *resource.MetadataResponse)
	SchemaMethod   func(context.Context, resource.SchemaRequest, *resource.SchemaResponse)
	CreateMethod   func(context.Context, resource.CreateRequest, *resource.CreateResponse)
	DeleteMethod   func(context.Context, resource.DeleteRequest, *resource.DeleteResponse)
	ReadMethod     func(context.Context, resource.ReadRequest, *resource.ReadResponse)
	UpdateMethod   func(context.Context, resource.UpdateRequest, *resource.UpdateResponse)
}

// Metadata satisfies the resource.Resource interface.
func (r *mockTPFResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	if r.MetadataMethod == nil {
		return
	}

	r.MetadataMethod(ctx, req, resp)
}

// Schema satisfies the resource.Resource interface.
func (r *mockTPFResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	if r.SchemaMethod == nil {
		return
	}

	r.SchemaMethod(ctx, req, resp)
}

// Create satisfies the resource.Resource interface.
func (r *mockTPFResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.CreateMethod == nil {
		return
	}

	r.CreateMethod(ctx, req, resp)
}

// Delete satisfies the resource.Resource interface.
func (r *mockTPFResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if r.DeleteMethod == nil {
		return
	}

	r.DeleteMethod(ctx, req, resp)
}

// Read satisfies the resource.Resource interface.
func (r *mockTPFResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.ReadMethod == nil {
		return
	}

	r.ReadMethod(ctx, req, resp)
}

// Update satisfies the resource.Resource interface.
func (r *mockTPFResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if r.UpdateMethod == nil {
		return
	}

	r.UpdateMethod(ctx, req, resp)
}

// mockTPFResourceWithIdentity extends mockTPFResource by also implementing
// resource.ResourceWithIdentity, so supportsIdentity() returns true.
type mockTPFResourceWithIdentity struct {
	mockTPFResource
}

var _ resource.ResourceWithIdentity = &mockTPFResourceWithIdentity{}

func (r *mockTPFResourceWithIdentity) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, _ *resource.IdentitySchemaResponse) {
}

func newMockTPFResourceWithIdentity() *mockTPFResourceWithIdentity {
	return &mockTPFResourceWithIdentity{
		mockTPFResource: mockTPFResource{
			SchemaMethod: func(ctx context.Context, request resource.SchemaRequest, response *resource.SchemaResponse) {
				response.Schema = newBaseSchema()
			},
			ReadMethod: func(ctx context.Context, request resource.ReadRequest, response *resource.ReadResponse) {
				response.State = tfsdk.State{
					Raw:    tftypes.Value{},
					Schema: nil,
				}
			},
		},
	}
}

func TestFilteredDiffExists(t *testing.T) {
	strVal := func(s string) *tftypes.Value {
		v := tftypes.NewValue(tftypes.String, s)
		return &v
	}
	nullVal := func() *tftypes.Value {
		v := tftypes.NewValue(tftypes.String, nil)
		return &v
	}
	unknownVal := func() *tftypes.Value {
		v := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
		return &v
	}

	cases := map[string]struct {
		rawDiff []tftypes.ValueDiff
		want    bool
	}{
		"EmptyDiff": {
			rawDiff: []tftypes.ValueDiff{},
			want:    false,
		},
		"PlannedNonNullPriorNull": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: strVal("foo"), Value2: nullVal()},
			},
			want: true,
		},
		"PlannedNonNullPriorNonNull": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: strVal("new"), Value2: strVal("old")},
			},
			want: true,
		},
		// Explicit removal: prior was set, planned is null. The fix ensures
		// this is not filtered out.
		"PlannedNullPriorNonNull": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: nullVal(), Value2: strVal("foo")},
			},
			want: true,
		},
		// Field was never specified; both sides are null — no real diff.
		"PlannedNullPriorNull": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: nullVal(), Value2: nullVal()},
			},
			want: false,
		},
		// Value1 nil means the child attribute has no individual planned value
		// (e.g. when its parent object is null). Should remain filtered.
		"PlannedNilPriorNonNull": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: nil, Value2: strVal("foo")},
			},
			want: false,
		},
		// Unknown planned value corresponds to a computed field — filtered.
		"PlannedUnknownPriorNonNull": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: unknownVal(), Value2: strVal("foo")},
			},
			want: false,
		},
		// Simulates optional nested object removal: child attribute diffs have
		// nil Value1, but the parent-level diff has null Value1 / non-null
		// Value2 and must be detected.
		"NestedObjectRemoval": {
			rawDiff: []tftypes.ValueDiff{
				{Value1: nil, Value2: strVal("ClusterIP")}, // child attr, Value1 nil
				{Value1: nil, Value2: strVal("Cluster")},   // child attr, Value1 nil
				{Value1: nullVal(), Value2: strVal("3")},   // parent object null → removal
			},
			want: true,
		},
	}

	client := &terraformPluginFrameworkExternalClient{}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := client.filteredDiffExists(context.TODO(), tc.rawDiff)
			if got != tc.want {
				t.Errorf("filteredDiffExists() = %v, want %v", got, tc.want)
			}
		})
	}
}

// diffGatingSchema is a Terraform Plugin Framework resource schema that covers
// the schema node kinds a reported diff path can point at: the computed-only
// attributes and their descendants, the atomic collection attributes and their
// elements, the nested attributes, the blocks and the dynamic attributes.
func diffGatingSchema() rschema.Schema {
	nested := map[string]rschema.Attribute{"x": rschema.StringAttribute{Optional: true}}
	return rschema.Schema{
		Attributes: map[string]rschema.Attribute{
			"opt":              rschema.StringAttribute{Optional: true},
			"opt_computed":     rschema.StringAttribute{Optional: true, Computed: true},
			"computed_only":    rschema.StringAttribute{Computed: true},
			"tags":             rschema.MapAttribute{Optional: true, ElementType: types.StringType},
			"computed_tags":    rschema.MapAttribute{Computed: true, ElementType: types.StringType},
			"opt_parent":       rschema.SingleNestedAttribute{Optional: true, Attributes: nested},
			"computed_parent":  rschema.SingleNestedAttribute{Computed: true, Attributes: nested},
			"opt_dynamic":      rschema.DynamicAttribute{Optional: true},
			"computed_dynamic": rschema.DynamicAttribute{Computed: true},
			// the add-on shape of the reported issue: an optional root with the
			// computed children, so that the removal of the root is detectable
			"add_ons": rschema.SingleNestedAttribute{
				Optional: true,
				Attributes: map[string]rschema.Attribute{
					"emissary": rschema.SingleNestedAttribute{
						Optional: true,
						Attributes: map[string]rschema.Attribute{
							"replicas": rschema.Int64Attribute{Optional: true, Computed: true},
						},
					},
				},
			},
		},
		Blocks: map[string]rschema.Block{
			"settings": rschema.SingleNestedBlock{Attributes: nested},
			"rules":    rschema.ListNestedBlock{NestedObject: rschema.NestedBlockObject{Attributes: nested}},
		},
	}
}

func TestFilteredDiffExistsComputedOnly(t *testing.T) {
	strVal := func(s string) *tftypes.Value {
		v := tftypes.NewValue(tftypes.String, s)
		return &v
	}
	nullVal := func() *tftypes.Value {
		v := tftypes.NewValue(tftypes.String, nil)
		return &v
	}
	unknownVal := func() *tftypes.Value {
		v := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
		return &v
	}
	// removal reports a diff where the previously set value at the given path
	// is now unset, i.e., the planned value is null and the prior value is not.
	removal := func(p *tftypes.AttributePath) tftypes.ValueDiff {
		return tftypes.ValueDiff{Path: p, Value1: nullVal(), Value2: strVal("prior")}
	}
	path := tftypes.NewAttributePath

	cases := map[string]struct {
		reason string
		diff   tftypes.ValueDiff
		want   bool
	}{
		"OptionalAttributeUnset": {
			reason: "Unsetting an optional attribute is a diff.",
			diff:   removal(path().WithAttributeName("opt")),
			want:   true,
		},
		"OptionalComputedAttributeUnset": {
			reason: "Unsetting an optional+computed attribute is a diff because it can be configured.",
			diff:   removal(path().WithAttributeName("opt_computed")),
			want:   true,
		},
		"ComputedOnlyAttributeUnset": {
			reason: "A computed-only attribute cannot be unset via the MR spec, so a null planned value is not a diff.",
			diff:   removal(path().WithAttributeName("computed_only")),
			want:   false,
		},
		"ComputedOnlyAttributeChanged": {
			reason: "A known and non-null planned value is a diff even for a computed-only attribute.",
			diff:   tftypes.ValueDiff{Path: path().WithAttributeName("computed_only"), Value1: strVal("planned"), Value2: strVal("prior")},
			want:   true,
		},
		"UnknownPlannedValue": {
			reason: "An unknown planned value corresponds to a computed field and is not a diff.",
			diff:   tftypes.ValueDiff{Path: path().WithAttributeName("opt"), Value1: unknownVal(), Value2: strVal("prior")},
			want:   false,
		},
		"OptionalMapElementUnset": {
			reason: "The elements of an atomic collection attribute are resolved to the enclosing attribute, which is configurable here.",
			diff:   removal(path().WithAttributeName("tags").WithElementKeyString("env")),
			want:   true,
		},
		"ComputedOnlyMapElementUnset": {
			reason: "The elements of an atomic collection attribute are resolved to the enclosing attribute, which is computed-only here.",
			diff:   removal(path().WithAttributeName("computed_tags").WithElementKeyString("env")),
			want:   false,
		},
		"AttributeUnderOptionalParentUnset": {
			reason: "A configurable attribute under a configurable parent can be unset.",
			diff:   removal(path().WithAttributeName("opt_parent").WithAttributeName("x")),
			want:   true,
		},
		"AttributeUnderComputedOnlyParentUnset": {
			reason: "Terraform does not allow a computed-only attribute to be configured, so its descendants cannot be unset either.",
			diff:   removal(path().WithAttributeName("computed_parent").WithAttributeName("x")),
			want:   false,
		},
		"OptionalNestedAttributeUnset": {
			reason: "Unsetting an optional nested attribute is a diff, which is the case reported for the add-ons.",
			diff:   removal(path().WithAttributeName("add_ons").WithAttributeName("emissary")),
			want:   true,
		},
		"ComputedChildOfOptionalNestedAttributeUnset": {
			reason: "An optional+computed child of a configurable nested attribute can be configured, so unsetting it is a diff.",
			diff:   removal(path().WithAttributeName("add_ons").WithAttributeName("emissary").WithAttributeName("replicas")),
			want:   true,
		},
		"DynamicSubPathUnderOptionalUnset": {
			reason: "A path under a dynamic attribute is resolved to the dynamic attribute itself, which is configurable here.",
			diff:   removal(path().WithAttributeName("opt_dynamic").WithAttributeName("foo")),
			want:   true,
		},
		"DynamicSubPathUnderComputedOnlyUnset": {
			reason: "A path under a dynamic attribute is resolved to the dynamic attribute itself, which is computed-only here.",
			diff:   removal(path().WithAttributeName("computed_dynamic").WithAttributeName("foo")),
			want:   false,
		},
		"BlockUnset": {
			reason: "A block is always configurable, so unsetting it is a diff.",
			diff:   removal(path().WithAttributeName("settings")),
			want:   true,
		},
		"BlockElementUnset": {
			reason: "A block element does not resolve to an attribute and the diff is preserved.",
			diff:   removal(path().WithAttributeName("rules").WithElementKeyInt(0)),
			want:   true,
		},
		"RootPathUnset": {
			reason: "The root path does not resolve to an attribute and the diff is preserved.",
			diff:   removal(path()),
			want:   true,
		},
	}

	n := &terraformPluginFrameworkExternalClient{resourceSchema: diffGatingSchema()}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := n.filteredDiffExists(context.TODO(), []tftypes.ValueDiff{tc.diff})
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("%s\nfilteredDiffExists(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// TestFilteredDiffExistsNestedAttributeRemoval reproduces the reported
// scenario, where an optional nested attribute with the computed children is
// removed from the MR spec, on the raw diff computed by Terraform itself. The
// child attributes of the removed object have no planned values at all, so only
// the diff reported for the removed object carries the null planned value.
func TestFilteredDiffExistsNestedAttributeRemoval(t *testing.T) {
	ctx := context.TODO()
	// addOnsSchema returns a resource schema with an "add_ons.emissary" nested
	// attribute whose children are computed. The emissary attribute itself is
	// either configurable or computed-only.
	addOnsSchema := func(emissaryComputedOnly bool) rschema.Schema {
		emissary := rschema.SingleNestedAttribute{
			Optional: true,
			Attributes: map[string]rschema.Attribute{
				"replicas":     rschema.Int64Attribute{Optional: true, Computed: true},
				"service_type": rschema.StringAttribute{Optional: true, Computed: true},
			},
		}
		if emissaryComputedOnly {
			emissary.Optional = false
			emissary.Computed = true
		}
		return rschema.Schema{
			Attributes: map[string]rschema.Attribute{
				"add_ons": rschema.SingleNestedAttribute{
					Optional:   true,
					Attributes: map[string]rschema.Attribute{"emissary": emissary},
				},
			},
		}
	}

	cases := map[string]struct {
		reason string
		sch    rschema.Schema
		want   bool
	}{
		"ConfigurableAddOnRemoved": {
			reason: "Removing a configurable nested attribute must be reported as a diff so that an update is issued.",
			sch:    addOnsSchema(false),
			want:   true,
		},
		"ComputedOnlyAddOnRemoved": {
			reason: "A computed-only nested attribute cannot be removed via the MR spec, so the raw diff of the provider is filtered.",
			sch:    addOnsSchema(true),
			want:   false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resourceType, ok := tc.sch.Type().TerraformType(ctx).(tftypes.Object)
			if !ok {
				t.Fatalf("%s\nresource schema type is not a tftypes.Object", tc.reason)
			}
			addOnsType := resourceType.AttributeTypes["add_ons"].(tftypes.Object)  //nolint:forcetypeassert // the type is known from the schema above
			emissaryType := addOnsType.AttributeTypes["emissary"].(tftypes.Object) //nolint:forcetypeassert // the type is known from the schema above
			addOns := func(emissary tftypes.Value) tftypes.Value {
				return tftypes.NewValue(resourceType, map[string]tftypes.Value{
					"add_ons": tftypes.NewValue(addOnsType, map[string]tftypes.Value{"emissary": emissary}),
				})
			}
			// the external resource has the add-on configured
			prior := addOns(tftypes.NewValue(emissaryType, map[string]tftypes.Value{
				"replicas":     tftypes.NewValue(tftypes.Number, 3),
				"service_type": tftypes.NewValue(tftypes.String, "ClusterIP"),
			}))
			// the add-on has been removed from the MR spec
			planned := addOns(tftypes.NewValue(emissaryType, nil))

			rawDiff, err := planned.Diff(prior)
			if err != nil {
				t.Fatalf("%s\ncannot diff the planned and the prior values: %v", tc.reason, err)
			}
			if len(rawDiff) == 0 {
				t.Fatalf("%s\nexpected a non-empty raw diff for the removed add-on", tc.reason)
			}

			n := &terraformPluginFrameworkExternalClient{resourceSchema: tc.sch}
			got := n.filteredDiffExists(ctx, rawDiff)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("%s\nfilteredDiffExists(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestFilterRequiresReplace(t *testing.T) {
	sch := rschema.Schema{
		Attributes: map[string]rschema.Attribute{
			"name": rschema.StringAttribute{
				Required: true,
			},
			"ssh_keys": rschema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
			},
			"nested_set": rschema.SetNestedAttribute{
				Optional: true,
				NestedObject: rschema.NestedAttributeObject{
					Attributes: map[string]rschema.Attribute{
						"name": rschema.StringAttribute{
							Required: true,
						},
						"keys": rschema.SetAttribute{
							Optional:    true,
							ElementType: types.StringType,
						},
					},
				},
			},
		},
		Blocks: map[string]rschema.Block{
			"import": rschema.SetNestedBlock{
				NestedObject: rschema.NestedBlockObject{
					Attributes: map[string]rschema.Attribute{
						"source": rschema.StringAttribute{
							Required: true,
						},
					},
					Blocks: map[string]rschema.Block{
						"header": rschema.SetNestedBlock{
							NestedObject: rschema.NestedBlockObject{
								Attributes: map[string]rschema.Attribute{
									"name": rschema.StringAttribute{
										Required: true,
									},
								},
							},
						},
					},
				},
			},
		},
	}
	tfType := sch.Type().TerraformType(context.TODO())
	valueOf := func(m map[string]any, typ tftypes.Type) tftypes.Value {
		v, err := tfValueFromMap(m, typ)
		if err != nil {
			t.Fatalf("cannot build value: %v", err)
		}
		return v
	}
	value := func(m map[string]any) tftypes.Value {
		return valueOf(m, tfType)
	}
	path := func(name string) *tftypes.AttributePath {
		return tftypes.NewAttributePath().WithAttributeName(name)
	}
	// elementPath is a path into a set element, as the framework reports it:
	// the element step carries the raw element, with absent collections null.
	elementPath := func(set string, element map[string]any, attr string) *tftypes.AttributePath {
		elementType := tfType.(tftypes.Object).AttributeTypes[set].(tftypes.Set).ElementType
		return path(set).WithElementKeyValue(valueOf(element, elementType)).WithAttributeName(attr)
	}
	newNestedSetElement := elementPath("nested_set", map[string]any{"name": "b"}, "name")
	newImportElement := elementPath("import", map[string]any{"source": "direct-upload"}, "source")
	pathStrings := func(paths []*tftypes.AttributePath) []string {
		if len(paths) == 0 {
			return nil
		}
		out := make([]string, 0, len(paths))
		for _, p := range paths {
			out = append(out, p.String())
		}
		return out
	}

	cases := map[string]struct {
		reason          string
		prior           map[string]any
		planned         map[string]any
		requiresReplace []*tftypes.AttributePath
		want            []string
	}{
		"UnchangedAttribute": {
			reason:          "A reported path whose prior and planned values are equal is a false positive.",
			prior:           map[string]any{"name": "a"},
			planned:         map[string]any{"name": "a"},
			requiresReplace: []*tftypes.AttributePath{path("name")},
			want:            nil,
		},
		"ChangedAttribute": {
			reason:          "A reported path whose value changed requires replacement.",
			prior:           map[string]any{"name": "a"},
			planned:         map[string]any{"name": "b"},
			requiresReplace: []*tftypes.AttributePath{path("name")},
			want:            []string{`AttributeName("name")`},
		},
		"NullVersusEmptyIsNotNormalizedHere": {
			reason:          "The filter compares the values it is given; null-versus-empty collections are normalized by getDiffPlanResponse before it runs.",
			prior:           map[string]any{"name": "a"},
			planned:         map[string]any{"name": "a", "ssh_keys": []any{}},
			requiresReplace: []*tftypes.AttributePath{path("ssh_keys")},
			want:            []string{`AttributeName("ssh_keys")`},
		},
		"NullBlockPlannedElement": {
			reason:          "A nested block that gains an element requires replacement.",
			prior:           map[string]any{"name": "a"},
			planned:         map[string]any{"name": "a", "import": []any{map[string]any{"source": "http-import"}}},
			requiresReplace: []*tftypes.AttributePath{path("import")},
			want:            []string{`AttributeName("import")`},
		},
		"EmptySetAttributePlannedElement": {
			reason:          "A set attribute that gains an element requires replacement.",
			prior:           map[string]any{"name": "a", "ssh_keys": []any{}},
			planned:         map[string]any{"name": "a", "ssh_keys": []any{"ssh-ed25519 AAAA"}},
			requiresReplace: []*tftypes.AttributePath{path("ssh_keys")},
			want:            []string{`AttributeName("ssh_keys")`},
		},
		"NewSetElementWithNullCollection": {
			reason:          "A path into a new set element whose inner collection is null in the path and empty in the normalized plan is found in the plan and requires replacement.",
			prior:           map[string]any{"name": "a", "nested_set": []any{map[string]any{"name": "a", "keys": []any{}}}},
			planned:         map[string]any{"name": "a", "nested_set": []any{map[string]any{"name": "a", "keys": []any{}}, map[string]any{"name": "b", "keys": []any{}}}},
			requiresReplace: []*tftypes.AttributePath{newNestedSetElement},
			want:            []string{newNestedSetElement.String()},
		},
		"NewBlockElementWithNestedBlock": {
			reason:          "The framework reports a new block element with its nested blocks null while the plan carries them empty; the path is found in the plan and requires replacement.",
			prior:           map[string]any{"name": "a", "import": []any{map[string]any{"source": "http-import", "header": []any{}}}},
			planned:         map[string]any{"name": "a", "import": []any{map[string]any{"source": "http-import", "header": []any{}}, map[string]any{"source": "direct-upload", "header": []any{}}}},
			requiresReplace: []*tftypes.AttributePath{newImportElement},
			want:            []string{newImportElement.String()},
		},
	}

	n := &terraformPluginFrameworkExternalClient{
		logger:         logTest,
		resourceSchema: sch,
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp := &tfprotov6.PlanResourceChangeResponse{RequiresReplace: tc.requiresReplace}
			if err := n.filterRequiresReplace(context.TODO(), resp, value(tc.prior), value(tc.planned)); err != nil {
				t.Fatalf("filterRequiresReplace(...): unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, pathStrings(resp.RequiresReplace)); diff != "" {
				t.Errorf("%s\nfilterRequiresReplace(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// nullAndEmptyCollectionsSchema holds the attribute shapes in which a null
// collection in the reconstructed prior state meets an empty collection in
// the plan: a top-level set with an empty default, a set inside a single
// nested attribute and a set inside the elements of a set nested attribute.
func nullAndEmptyCollectionsSchema() rschema.Schema {
	keys := rschema.SetAttribute{
		Optional:    true,
		Computed:    true,
		ElementType: types.StringType,
	}
	return rschema.Schema{
		Attributes: map[string]rschema.Attribute{
			"id": rschema.StringAttribute{
				Computed: true,
			},
			"name": rschema.StringAttribute{
				Required: true,
			},
			"ssh_keys": keys,
			"obj": rschema.SingleNestedAttribute{
				Optional: true,
				Attributes: map[string]rschema.Attribute{
					"keys": keys,
				},
			},
			"nested_set": rschema.SetNestedAttribute{
				Optional: true,
				NestedObject: rschema.NestedAttributeObject{
					Attributes: map[string]rschema.Attribute{
						"name": rschema.StringAttribute{
							Required: true,
						},
						"keys": keys,
					},
				},
			},
		},
	}
}

// TestTPFObserveNullAndEmptyCollections covers the state a resource is in
// after a provider restart or once its status is dropped: the prior state
// reconstructed from the MR has unset collections as null, the plan carries
// them as empty collections and lists the path under RequiresReplace. The
// resource must be observed as up to date and the following Update must not
// be refused as a replacement, while a collection that gains an element still
// is a diff that requires replacement.
func TestTPFObserveNullAndEmptyCollections(t *testing.T) {
	path := func(name string) *tftypes.AttributePath {
		return tftypes.NewAttributePath().WithAttributeName(name)
	}
	cases := map[string]struct {
		reason          string
		prior           map[string]any
		planned         map[string]any
		requiresReplace *tftypes.AttributePath
		wantUpToDate    bool
		wantUpdateErr   bool
	}{
		"SetAttributeEmptyDefault": {
			reason:          "A set attribute that is null in the prior state and empty in the plan is not a diff and not a replacement.",
			prior:           map[string]any{"id": "example-id", "name": "example"},
			planned:         map[string]any{"id": "example-id", "name": "example", "ssh_keys": []any{}},
			requiresReplace: path("ssh_keys"),
			wantUpToDate:    true,
		},
		"SetAttributePlannedNullPriorEmpty": {
			reason:          "The comparison is symmetric: an empty prior against a null plan is not a diff either.",
			prior:           map[string]any{"id": "example-id", "name": "example", "ssh_keys": []any{}},
			planned:         map[string]any{"id": "example-id", "name": "example"},
			requiresReplace: path("ssh_keys"),
			wantUpToDate:    true,
		},
		"SetAttributeInsideSingleNestedAttribute": {
			reason:          "A null set inside a single nested attribute is normalized before the parent object is compared.",
			prior:           map[string]any{"id": "example-id", "name": "example", "obj": map[string]any{}},
			planned:         map[string]any{"id": "example-id", "name": "example", "obj": map[string]any{"keys": []any{}}},
			requiresReplace: path("obj"),
			wantUpToDate:    true,
		},
		"SetAttributeInsideSetNestedAttribute": {
			reason:          "A null set inside a set element is normalized before the elements are matched by value.",
			prior:           map[string]any{"id": "example-id", "name": "example", "nested_set": []any{map[string]any{"name": "a"}}},
			planned:         map[string]any{"id": "example-id", "name": "example", "nested_set": []any{map[string]any{"name": "a", "keys": []any{}}}},
			requiresReplace: path("nested_set"),
			wantUpToDate:    true,
		},
		"SetAttributeGainsElement": {
			reason:          "A set attribute that gains an element is a diff and keeps its replacement requirement.",
			prior:           map[string]any{"id": "example-id", "name": "example"},
			planned:         map[string]any{"id": "example-id", "name": "example", "ssh_keys": []any{"ssh-ed25519 AAAA"}},
			requiresReplace: path("ssh_keys"),
			wantUpToDate:    false,
			wantUpdateErr:   true,
		},
		"SetNestedAttributeGainsElement": {
			reason:          "A set nested attribute that gains an element is a diff and keeps its replacement requirement.",
			prior:           map[string]any{"id": "example-id", "name": "example", "nested_set": []any{map[string]any{"name": "a"}}},
			planned:         map[string]any{"id": "example-id", "name": "example", "nested_set": []any{map[string]any{"name": "a", "keys": []any{}}, map[string]any{"name": "b", "keys": []any{}}}},
			requiresReplace: path("nested_set"),
			wantUpToDate:    false,
			wantUpdateErr:   true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tcfg := testConfiguration{
				r: &mockTPFResource{
					SchemaMethod: func(_ context.Context, _ resource.SchemaRequest, response *resource.SchemaResponse) {
						response.Schema = nullAndEmptyCollectionsSchema()
					},
				},
				cfg: newBaseUpjetConfig(),
				obj: fake.Terraformed{
					Parameterizable: fake.Parameterizable{Parameters: map[string]any{"name": "example"}},
					Observable:      fake.Observable{Observation: map[string]any{}},
				},
				params:              map[string]any{"id": "example-id", "name": "example"},
				currentStateMap:     tc.prior,
				plannedStateMap:     tc.planned,
				newStateMap:         tc.planned,
				planRequiresReplace: []*tftypes.AttributePath{tc.requiresReplace},
			}
			tpfExternal := prepareTPFExternalWithTestConfig(tcfg)

			obs, err := tpfExternal.Observe(context.TODO(), &tcfg.obj)
			if err != nil {
				t.Fatalf("%s\nObserve(...): unexpected error: %v", tc.reason, err)
			}
			if !obs.ResourceExists {
				t.Errorf("%s\nObserve(...): want ResourceExists, got %+v", tc.reason, obs)
			}
			if diff := cmp.Diff(tc.wantUpToDate, obs.ResourceUpToDate); diff != "" {
				t.Errorf("%s\nObserve(...) ResourceUpToDate: -want, +got:\n%s", tc.reason, diff)
			}
			_, err = tpfExternal.Update(context.TODO(), &tcfg.obj)
			if diff := cmp.Diff(tc.wantUpdateErr, err != nil); diff != "" {
				t.Errorf("%s\nUpdate(...) returned error %v: -wantErr, +gotErr:\n%s", tc.reason, err, diff)
			}
		})
	}
}

func TestNullCollectionsAsEmpty(t *testing.T) {
	strSet := tftypes.Set{ElementType: tftypes.String}
	strList := tftypes.List{ElementType: tftypes.String}
	strMap := tftypes.Map{ElementType: tftypes.String}
	inner := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"keys": strSet}}
	typ := tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"s":   strSet,
		"l":   strList,
		"m":   strMap,
		"str": tftypes.String,
		"o":   inner,
		"ns":  tftypes.Set{ElementType: inner},
	}}
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	elems := func(vals ...tftypes.Value) []tftypes.Value { return vals }

	cases := map[string]struct {
		reason string
		in     tftypes.Value
		want   tftypes.Value
	}{
		"NullCollectionsBecomeEmptyAtEveryDepth": {
			reason: "Null lists, sets and maps become empty at the top level, inside an object and inside set elements; other null values are kept.",
			in: tftypes.NewValue(typ, map[string]tftypes.Value{
				"s":   tftypes.NewValue(strSet, nil),
				"l":   tftypes.NewValue(strList, nil),
				"m":   tftypes.NewValue(strMap, nil),
				"str": tftypes.NewValue(tftypes.String, nil),
				"o":   tftypes.NewValue(inner, map[string]tftypes.Value{"keys": tftypes.NewValue(strSet, nil)}),
				"ns":  tftypes.NewValue(tftypes.Set{ElementType: inner}, elems(tftypes.NewValue(inner, map[string]tftypes.Value{"keys": tftypes.NewValue(strSet, nil)}))),
			}),
			want: tftypes.NewValue(typ, map[string]tftypes.Value{
				"s":   tftypes.NewValue(strSet, elems()),
				"l":   tftypes.NewValue(strList, elems()),
				"m":   tftypes.NewValue(strMap, map[string]tftypes.Value{}),
				"str": tftypes.NewValue(tftypes.String, nil),
				"o":   tftypes.NewValue(inner, map[string]tftypes.Value{"keys": tftypes.NewValue(strSet, elems())}),
				"ns":  tftypes.NewValue(tftypes.Set{ElementType: inner}, elems(tftypes.NewValue(inner, map[string]tftypes.Value{"keys": tftypes.NewValue(strSet, elems())}))),
			}),
		},
		"NullObjectsUnknownAndNonEmptyValuesAreKept": {
			reason: "A null object stays null, an unknown collection stays unknown and collections with elements are untouched.",
			in: tftypes.NewValue(typ, map[string]tftypes.Value{
				"s":   tftypes.NewValue(strSet, tftypes.UnknownValue),
				"l":   tftypes.NewValue(strList, elems(str("a"))),
				"m":   tftypes.NewValue(strMap, map[string]tftypes.Value{"k": str("v")}),
				"str": str("x"),
				"o":   tftypes.NewValue(inner, nil),
				"ns":  tftypes.NewValue(tftypes.Set{ElementType: inner}, nil),
			}),
			want: tftypes.NewValue(typ, map[string]tftypes.Value{
				"s":   tftypes.NewValue(strSet, tftypes.UnknownValue),
				"l":   tftypes.NewValue(strList, elems(str("a"))),
				"m":   tftypes.NewValue(strMap, map[string]tftypes.Value{"k": str("v")}),
				"str": str("x"),
				"o":   tftypes.NewValue(inner, nil),
				"ns":  tftypes.NewValue(tftypes.Set{ElementType: inner}, elems()),
			}),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := nullCollectionsAsEmpty(tc.in)
			if err != nil {
				t.Fatalf("%s\nnullCollectionsAsEmpty(...): unexpected error: %v", tc.reason, err)
			}
			if !got.Equal(tc.want) {
				t.Errorf("%s\nnullCollectionsAsEmpty(...):\nwant: %s\ngot:  %s", tc.reason, tc.want, got)
			}
		})
	}
}

func TestTFValueToGoValueNumber(t *testing.T) {
	type args struct {
		number string
	}
	type want struct {
		value any
		err   error
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"Integer": {
			reason: "An integer in the int64 range is converted to an int64.",
			args:   args{number: "1000"},
			want:   want{value: int64(1000)},
		},
		"MaxInt64": {
			reason: "The largest int64 is converted to an int64.",
			args:   args{number: "9223372036854775807"},
			want:   want{value: int64(math.MaxInt64)},
		},
		"IntegerAboveMaxInt64": {
			reason: "The first integer above the int64 range is converted to a float64.",
			args:   args{number: "9223372036854775808"},
			want:   want{value: float64(1 << 63)},
		},
		"LargeInteger": {
			reason: "An integer-valued number far above the int64 range is converted to a float64.",
			args:   args{number: "1e50"},
			want:   want{value: 1e50},
		},
		"LargeNegativeInteger": {
			reason: "An integer-valued number far below the int64 range is converted to a float64.",
			args:   args{number: "-1e50"},
			want:   want{value: -1e50},
		},
		"Fraction": {
			reason: "A number that is not an integer is converted to a float64.",
			args:   args{number: "1e-50"},
			want:   want{value: 1e-50},
		},
		"Float64Overflow": {
			reason: "A number above the float64 range is rejected.",
			args:   args{number: "1e400"},
			want:   want{err: cmpopts.AnyError},
		},
		"Float64Underflow": {
			reason: "A number too small for a float64 is rejected.",
			args:   args{number: "1e-400"},
			want:   want{err: cmpopts.AnyError},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// terraform-plugin-go decodes numbers with the same precision
			number, _, err := big.ParseFloat(tc.args.number, 10, 512, big.ToNearestEven)
			if err != nil {
				t.Fatalf("\n%s\nbig.ParseFloat(%q): unexpected error: %v", tc.reason, tc.args.number, err)
			}
			got, err := tfValueToGoValue(tftypes.NewValue(tftypes.Number, number))
			if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ntfValueToGoValue(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.value, got); diff != "" {
				t.Errorf("\n%s\ntfValueToGoValue(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestTPFPrivateStatePropagation(t *testing.T) {
	stored := []byte(`{"stored":"MQ=="}`)
	planned := []byte(`{"planned":"Mg=="}`)
	returned := []byte(`{"returned":"Mw=="}`)
	failed := []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: "failure"}}
	existing := map[string]any{"id": "example-id", "name": "example"}
	observe := func(n *terraformPluginFrameworkExternalClient, mg xpresource.Managed) error {
		_, err := n.Observe(context.TODO(), mg)
		return err
	}
	create := func(n *terraformPluginFrameworkExternalClient, mg xpresource.Managed) error {
		_, err := n.Create(context.TODO(), mg)
		return err
	}
	update := func(n *terraformPluginFrameworkExternalClient, mg xpresource.Managed) error {
		_, err := n.Update(context.TODO(), mg)
		return err
	}
	deleteFn := func(n *terraformPluginFrameworkExternalClient, mg xpresource.Managed) error {
		_, err := n.Delete(context.TODO(), mg)
		return err
	}
	type args struct {
		testConfiguration
		priorState map[string]any
		stored     []byte
		planned    []byte
		annotation string
		deleted    bool
		// patchErr makes saving the annotation fail
		patchErr error
		// unknownApplyState makes the apply return a state with an unknown id
		unknownApplyState bool
		call              func(*terraformPluginFrameworkExternalClient, xpresource.Managed) error
	}
	type want struct {
		stateID        string
		readPrivate    []byte
		planPrivate    []byte
		applyPrivate   []byte
		tracker        []byte
		plannedPrivate []byte
		annotation     string
		patches        int
		err            error
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"Observe": {
			reason: "Observe should read and plan with the stored private state, keep what the provider returns and persist it.",
			args: args{
				testConfiguration: testConfiguration{
					currentStateMap:    existing,
					plannedStateMap:    existing,
					readPrivate:        returned,
					planPlannedPrivate: planned,
				},
				stored: stored,
				call:   observe,
			},
			want: want{
				stateID:        "example-id",
				readPrivate:    stored,
				planPrivate:    returned,
				tracker:        returned,
				plannedPrivate: planned,
				annotation:     string(returned),
				patches:        1,
			},
		},
		"ObservePlanFailed": {
			reason: "Observe should persist the private state the provider returns before it plans, so that a failing plan does not keep it from being saved.",
			args: args{
				testConfiguration: testConfiguration{
					currentStateMap: existing,
					plannedStateMap: existing,
					readPrivate:     returned,
					planErr:         errors.New("plan failed"),
				},
				stored: stored,
				call:   observe,
			},
			want: want{
				stateID:     "example-id",
				readPrivate: stored,
				planPrivate: returned,
				tracker:     returned,
				annotation:  string(returned),
				patches:     1,
				err:         cmpopts.AnyError,
			},
		},
		"ObserveNotFound": {
			reason: "Observe should clear the private state of an external resource it cannot find, but only record the removal, so that a resource an eventually consistent API does not return yet keeps its private state.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: map[string]any{"name": "example"},
					readPrivate:     returned,
				},
				stored:     stored,
				annotation: string(stored),
				call:       observe,
			},
			want: want{
				readPrivate: stored,
			},
		},
		"ObserveDeleted": {
			reason: "Observe should persist the private state of a resource that is being deleted, so that a restart during the deletion does not lose it.",
			args: args{
				testConfiguration: testConfiguration{
					currentStateMap: existing,
					plannedStateMap: existing,
					readPrivate:     returned,
				},
				stored:  stored,
				deleted: true,
				call:    observe,
			},
			want: want{
				stateID:     "example-id",
				readPrivate: stored,
				planPrivate: returned,
				tracker:     returned,
				annotation:  string(returned),
				patches:     1,
			},
		},
		"ObserveDeletedPersistFailed": {
			reason: "Observe should not fail when it cannot persist the private state of a resource that is being deleted, so that Delete is still called.",
			args: args{
				testConfiguration: testConfiguration{
					currentStateMap: existing,
					plannedStateMap: existing,
					readPrivate:     returned,
				},
				stored:   stored,
				deleted:  true,
				patchErr: errors.New("patch failed"),
				call:     observe,
			},
			want: want{
				stateID:     "example-id",
				readPrivate: stored,
				planPrivate: returned,
				tracker:     returned,
				patches:     1,
			},
		},
		"Create": {
			reason: "Create should apply with the planned private state, keep what the provider returns and record it on the managed resource.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: map[string]any{"name": "example"},
					newStateMap:     existing,
					applyPrivate:    returned,
				},
				planned: planned,
				call:    create,
			},
			want: want{
				stateID:        "example-id",
				applyPrivate:   planned,
				tracker:        returned,
				plannedPrivate: planned,
				annotation:     string(returned),
			},
		},
		"CreateFailed": {
			reason: "Create should keep the private state the provider returns with a failure, together with the partial state.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: map[string]any{"name": "example"},
					applyPrivate:    returned,
					applyDiags:      failed,
				},
				planned: planned,
				call:    create,
			},
			want: want{
				applyPrivate:   planned,
				tracker:        returned,
				plannedPrivate: planned,
				err:            cmpopts.AnyError,
			},
		},
		"Update": {
			reason: "Update should apply with the planned private state and keep what the provider returns.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: existing,
					newStateMap:     existing,
					applyPrivate:    returned,
				},
				stored:  stored,
				planned: planned,
				call:    update,
			},
			want: want{
				stateID:        "example-id",
				applyPrivate:   planned,
				tracker:        returned,
				plannedPrivate: planned,
			},
		},
		"UpdateFailedWithPartialState": {
			reason: "Update should keep a partial state the provider returns with a failure together with its private state.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: existing,
					newStateMap:     map[string]any{"id": "partial-id", "name": "example"},
					applyPrivate:    returned,
					applyDiags:      failed,
				},
				stored:  stored,
				planned: planned,
				call:    update,
			},
			want: want{
				stateID:        "partial-id",
				applyPrivate:   planned,
				tracker:        returned,
				plannedPrivate: planned,
				err:            cmpopts.AnyError,
			},
		},
		"UpdateFailedWithoutState": {
			reason: "Update should keep the prior state and private state when the provider returns no state with a failure.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: existing,
					applyPrivate:    returned,
					applyDiags:      failed,
				},
				priorState: existing,
				stored:     stored,
				planned:    planned,
				call:       update,
			},
			want: want{
				stateID:        "example-id",
				applyPrivate:   planned,
				tracker:        stored,
				plannedPrivate: planned,
				err:            cmpopts.AnyError,
			},
		},
		"UpdateFailedWithUnknownState": {
			reason: "Update should keep the prior state and private state when the provider returns a state with unknown values with a failure.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: existing,
					applyPrivate:    returned,
					applyDiags:      failed,
				},
				priorState:        existing,
				stored:            stored,
				planned:           planned,
				unknownApplyState: true,
				call:              update,
			},
			want: want{
				stateID:        "example-id",
				applyPrivate:   planned,
				tracker:        stored,
				plannedPrivate: planned,
				err:            cmpopts.AnyError,
			},
		},
		"Delete": {
			reason: "Delete should apply with the stored private state, as it is not planned, and clear it once the external resource is gone.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: existing,
					applyPrivate:    returned,
				},
				stored:  stored,
				planned: planned,
				call:    deleteFn,
			},
			want: want{
				applyPrivate:   stored,
				plannedPrivate: planned,
			},
		},
		"DeleteFailedWithPartialState": {
			reason: "Delete should keep a state the provider returns with a failure together with its private state, so that the retry gets them.",
			args: args{
				testConfiguration: testConfiguration{
					plannedStateMap: existing,
					newStateMap:     map[string]any{"id": "partial-id", "name": "example"},
					applyPrivate:    returned,
					applyDiags:      failed,
				},
				priorState: existing,
				stored:     stored,
				planned:    planned,
				call:       deleteFn,
			},
			want: want{
				stateID:        "partial-id",
				applyPrivate:   stored,
				tracker:        returned,
				plannedPrivate: planned,
				err:            cmpopts.AnyError,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var readReq *tfprotov6.ReadResourceRequest
			var planReq *tfprotov6.PlanResourceChangeRequest
			var applyReq *tfprotov6.ApplyResourceChangeRequest
			tc.args.r = newMockBaseTPFResource()
			tc.args.cfg = newBaseUpjetConfig()
			tc.args.obj = newBaseObject()
			tc.args.capturedReadRequest = &readReq
			tc.args.capturedPlanRequest = &planReq
			tc.args.capturedApplyRequest = &applyReq
			patches := 0
			tc.args.kube = &test.MockClient{MockPatch: func(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
				patches++
				return tc.args.patchErr
			}}
			if tc.args.annotation != "" {
				tc.args.obj.SetAnnotations(map[string]string{upresource.AnnotationKeyPrivateRawAttribute: tc.args.annotation})
			}
			if tc.args.deleted {
				tc.args.obj.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			}
			n := prepareTPFExternalWithTestConfig(tc.args.testConfiguration)
			if tc.args.unknownApplyState {
				srv := n.server.(*mockTPFProviderServer)
				apply := srv.ApplyResourceChangeFn
				srv.ApplyResourceChangeFn = func(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
					resp, err := apply(ctx, req)
					resp.NewState = unknownIDState(t, n.resourceValueTerraformType)
					return resp, err
				}
			}
			if tc.args.priorState != nil {
				prior, err := protov6DynamicValueFromMap(tc.args.priorState, n.resourceValueTerraformType)
				if err != nil {
					t.Fatalf("cannot build the prior state: %v", err)
				}
				n.opTracker.SetFrameworkTFState(prior)
			}
			n.opTracker.SetFrameworkPrivate(tc.args.stored)
			n.plannedPrivate = tc.args.planned

			err := tc.args.call(n, &tc.args.obj)
			if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("\n%s\n-want error, +got error:\n%s", tc.reason, diff)
			}
			got := want{
				tracker:        n.opTracker.GetFrameworkPrivate(),
				plannedPrivate: n.plannedPrivate,
				annotation:     tc.args.obj.GetAnnotations()[upresource.AnnotationKeyPrivateRawAttribute],
				patches:        patches,
			}
			got.stateID = trackedStateID(t, n)
			if readReq != nil {
				got.readPrivate = readReq.Private
			}
			if planReq != nil {
				got.planPrivate = planReq.PriorPrivate
			}
			if applyReq != nil {
				got.applyPrivate = applyReq.PlannedPrivate
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(want{}), cmpopts.IgnoreFields(want{}, "err"), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("\n%s\n-want private state, +got private state:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestTPFPersistPrivate(t *testing.T) {
	key := upresource.AnnotationKeyPrivateRawAttribute
	private := []byte(`{"token":"MQ=="}`)
	tooLarge := []byte(strings.Repeat("p", apivalidation.TotalAnnotationSizeLimitB))
	errConflict := kerrors.NewConflict(schema.GroupResource{}, "example", errors.New("changed"))
	type args struct {
		annotations     map[string]string
		private         []byte
		observationMode ObservationMode
		patchErr        error
	}
	type want struct {
		patch           map[string]any
		annotations     map[string]string
		resourceVersion string
		err             error
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"Unchanged": {
			reason: "An unchanged private state should not be written.",
			args: args{
				annotations: map[string]string{key: string(private)},
				private:     private,
			},
			want: want{
				annotations:     map[string]string{key: string(private)},
				resourceVersion: "1",
			},
		},
		"UnchangedEmpty": {
			reason: "An empty private state should not be written for a managed resource without one.",
			args: args{
				annotations: map[string]string{xpmeta.AnnotationKeyExternalName: "example-id"},
			},
			want: want{
				annotations:     map[string]string{xpmeta.AnnotationKeyExternalName: "example-id"},
				resourceVersion: "1",
			},
		},
		"Set": {
			reason: "A new private state should be patched into its annotation only, under an optimistic lock.",
			args: args{
				annotations: map[string]string{xpmeta.AnnotationKeyExternalName: "example-id"},
				private:     private,
			},
			want: want{
				patch:           map[string]any{"annotations": map[string]any{key: string(private)}, "resourceVersion": "1"},
				annotations:     map[string]string{xpmeta.AnnotationKeyExternalName: "example-id", key: string(private)},
				resourceVersion: "2",
			},
		},
		"Remove": {
			reason: "The annotation should be removed when the private state is cleared.",
			args: args{
				annotations: map[string]string{xpmeta.AnnotationKeyExternalName: "example-id", key: string(private)},
			},
			want: want{
				patch:           map[string]any{"annotations": map[string]any{key: nil}, "resourceVersion": "1"},
				annotations:     map[string]string{xpmeta.AnnotationKeyExternalName: "example-id"},
				resourceVersion: "2",
			},
		},
		"LocalState": {
			reason: "Nothing should be written when observing the local state.",
			args: args{
				private:         private,
				observationMode: UseLocalState,
			},
			want: want{
				resourceVersion: "1",
			},
		},
		"ResourceGone": {
			reason: "A managed resource that is gone should not be an error.",
			args: args{
				private:  private,
				patchErr: kerrors.NewNotFound(schema.GroupResource{}, "example"),
			},
			want: want{
				patch:           map[string]any{"annotations": map[string]any{key: string(private)}, "resourceVersion": "1"},
				resourceVersion: "1",
			},
		},
		"PatchFailed": {
			reason: "A failed patch should be returned and leave the managed resource unchanged.",
			args: args{
				private:  private,
				patchErr: errConflict,
			},
			want: want{
				patch:           map[string]any{"annotations": map[string]any{key: string(private)}, "resourceVersion": "1"},
				resourceVersion: "1",
				err:             errors.Wrap(errConflict, "cannot persist the Terraform private state on the managed resource"),
			},
		},
		"TooLarge": {
			reason: "A private state that does not fit into the annotations should be a clear error.",
			args: args{
				private: tooLarge,
			},
			want: want{
				resourceVersion: "1",
				err:             errors.Wrapf(apivalidation.ValidateAnnotationsSize(map[string]string{key: string(tooLarge)}), "cannot store the Terraform private state of %d bytes in the %q annotation", len(tooLarge), key),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var patch map[string]any
			n := prepareTPFExternalWithTestConfig(testConfiguration{
				r:   newMockBaseTPFResource(),
				cfg: newBaseUpjetConfig(),
				kube: &test.MockClient{MockPatch: func(_ context.Context, obj client.Object, p client.Patch, _ ...client.PatchOption) error {
					patch = patchedMetadata(t, p, obj)
					obj.SetResourceVersion("2")
					return tc.args.patchErr
				}},
			})
			n.observationMode = tc.args.observationMode
			n.opTracker.SetFrameworkPrivate(tc.args.private)
			obj := newBaseObject()
			obj.SetAnnotations(tc.args.annotations)
			obj.SetResourceVersion("1")

			err := n.persistPrivate(context.TODO(), &obj)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\npersistPrivate(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.patch, patch); diff != "" {
				t.Errorf("\n%s\npersistPrivate(...): -want patch, +got patch:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.annotations, obj.GetAnnotations(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("\n%s\npersistPrivate(...): -want annotations, +got annotations:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.resourceVersion, obj.GetResourceVersion()); diff != "" {
				t.Errorf("\n%s\npersistPrivate(...): -want resource version, +got resource version:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestTPFPrivateStateRestart(t *testing.T) {
	type want struct {
		patchesAfterCreate int
	}
	cases := map[string]struct {
		reason string
		async  bool
		want
	}{
		"Sync": {
			reason: "Create should record the private state with the external name, and after a restart, read, plan and delete should get it from the annotation without any write.",
		},
		"Async": {
			reason: "The first Observe after an async create should persist the private state, and after a restart, read, plan and delete should get it from the annotation without any write.",
			async:  true,
			want: want{
				patchesAfterCreate: 1,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newPrivateStateCheckingServer(t)
			var mu sync.Mutex
			patches := 0
			kube := &test.MockClient{MockPatch: func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				mu.Lock()
				defer mu.Unlock()
				patches++
				obj.SetResourceVersion(strconv.Itoa(patches + 1))
				return nil
			}}
			getPatches := func() int {
				mu.Lock()
				defer mu.Unlock()
				return patches
			}
			obj := newBaseObject()
			obj.SetName("example")
			obj.SetUID(ktypes.UID("private-state-restart-" + name))
			obj.SetResourceVersion("1")
			cfg := newBaseUpjetConfig()
			ots := NewOperationStore(logTest)

			n := connectTPFWithServer(t, kube, ots, cfg, &obj, srv)
			if _, err := n.Observe(context.TODO(), &obj); err != nil {
				t.Fatalf("\n%s\nObserve(...) before create: %v", tc.reason, err)
			}
			if tc.async {
				created := make(chan error, 1)
				a := &terraformPluginFrameworkAsyncExternalClient{
					terraformPluginFrameworkExternalClient: n,
					callback: CallbackFns{CreateFn: func(ktypes.NamespacedName) terraform.CallbackFn {
						return func(err error, _ context.Context) error {
							created <- err
							return nil
						}
					}},
				}
				if _, err := a.Create(context.TODO(), &obj); err != nil {
					t.Fatalf("\n%s\nCreate(...): %v", tc.reason, err)
				}
				select {
				case err := <-created:
					if err != nil {
						t.Fatalf("\n%s\nasync Create(...): %v", tc.reason, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("\n%s\nasync Create(...) did not finish", tc.reason)
				}
			} else if _, err := n.Create(context.TODO(), &obj); err != nil {
				t.Fatalf("\n%s\nCreate(...): %v", tc.reason, err)
			}
			n = connectTPFWithServer(t, kube, ots, cfg, &obj, srv)
			if _, err := n.Observe(context.TODO(), &obj); err != nil {
				t.Fatalf("\n%s\nObserve(...) after create: %v", tc.reason, err)
			}
			if diff := cmp.Diff(tc.want.patchesAfterCreate, getPatches()); diff != "" {
				t.Errorf("\n%s\nObserve(...) after create: -want patches, +got patches:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(privateStateToken, obj.GetAnnotations()[upresource.AnnotationKeyPrivateRawAttribute]); diff != "" {
				t.Errorf("\n%s\n-want annotation, +got annotation:\n%s", tc.reason, diff)
			}

			// A restart loses the operation tracker store.
			n = connectTPFWithServer(t, kube, NewOperationStore(logTest), cfg, &obj, srv)
			obs, err := n.Observe(context.TODO(), &obj)
			if err != nil {
				t.Fatalf("\n%s\nObserve(...) after restart: %v", tc.reason, err)
			}
			if diff := cmp.Diff(managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, obs, cmpopts.IgnoreFields(managed.ExternalObservation{}, "ResourceLateInitialized")); diff != "" {
				t.Errorf("\n%s\nObserve(...) after restart: -want, +got:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.patchesAfterCreate, getPatches()); diff != "" {
				t.Errorf("\n%s\nObserve(...) without a change: -want patches, +got patches:\n%s", tc.reason, diff)
			}
			if _, err := n.Delete(context.TODO(), &obj); err != nil {
				t.Fatalf("\n%s\nDelete(...) after restart: %v", tc.reason, err)
			}
		})
	}
}

// unknownIDState returns a state of the given type whose id is unknown, as a
// provider can return when it saves the planned state and then fails.
func unknownIDState(t *testing.T, ty tftypes.Type) *tfprotov6.DynamicValue {
	t.Helper()
	attrs := map[string]tftypes.Value{}
	for name, at := range ty.(tftypes.Object).AttributeTypes {
		attrs[name] = tftypes.NewValue(at, nil)
	}
	attrs["id"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	attrs["name"] = tftypes.NewValue(tftypes.String, "example")
	dv, err := tfprotov6.NewDynamicValue(ty, tftypes.NewValue(ty, attrs))
	if err != nil {
		t.Fatalf("cannot build a state with an unknown id: %v", err)
	}
	return &dv
}

// trackedStateID returns the id of the Terraform state the given external
// client's operation tracker holds, or "" if it holds none.
func trackedStateID(t *testing.T, n *terraformPluginFrameworkExternalClient) string {
	t.Helper()
	st := n.opTracker.GetFrameworkTFState()
	if st == nil {
		return ""
	}
	v, err := st.Unmarshal(n.resourceValueTerraformType)
	if err != nil {
		t.Fatalf("cannot unmarshal the tracked state: %v", err)
	}
	if v.IsNull() {
		return ""
	}
	m, err := tfValueToGoValue(v)
	if err != nil {
		t.Fatalf("cannot convert the tracked state: %v", err)
	}
	id, _ := m.(map[string]any)["id"].(string)
	return id
}

// privateStateToken is the private state the provider server
// newPrivateStateCheckingServer returns issues on create.
const privateStateToken = `{"token":"InNlY3JldCI="}`

// newPrivateStateCheckingServer returns a provider server for the base schema
// whose resource checks its private state, as some providers do: it issues
// privateStateToken on create and fails every later read, plan and apply that
// does not send it back.
func newPrivateStateCheckingServer(t *testing.T) *mockTPFProviderServer {
	t.Helper()
	ty := newBaseSchema().Type().TerraformType(context.TODO())
	toMap := func(dv *tfprotov6.DynamicValue) map[string]any {
		if dv == nil {
			return nil
		}
		v, err := dv.Unmarshal(ty)
		if err != nil || v.IsNull() {
			return nil
		}
		m, err := tfValueToGoValue(v)
		if err != nil {
			return nil
		}
		return m.(map[string]any)
	}
	toDynamic := func(m map[string]any) *tfprotov6.DynamicValue {
		dv, err := protov6DynamicValueFromMap(m, ty)
		if err != nil {
			t.Fatalf("cannot build a dynamic value: %v", err)
		}
		return dv
	}
	created := func(m map[string]any) bool {
		id, ok := m["id"].(string)
		return ok && id != ""
	}
	check := func(rpc string, private []byte) []*tfprotov6.Diagnostic {
		if string(private) == privateStateToken {
			return nil
		}
		return []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: rpc + ": missing private state"}}
	}
	return &mockTPFProviderServer{
		ReadResourceFn: func(_ context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
			if !created(toMap(req.CurrentState)) {
				return &tfprotov6.ReadResourceResponse{NewState: toDynamic(nil)}, nil
			}
			if d := check("read", req.Private); d != nil {
				return &tfprotov6.ReadResourceResponse{Diagnostics: d}, nil
			}
			return &tfprotov6.ReadResourceResponse{NewState: req.CurrentState, Private: req.Private}, nil
		},
		PlanResourceChangeFn: func(_ context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
			if !created(toMap(req.PriorState)) {
				return &tfprotov6.PlanResourceChangeResponse{PlannedState: req.ProposedNewState, PlannedPrivate: []byte(privateStateToken)}, nil
			}
			if d := check("plan", req.PriorPrivate); d != nil {
				return &tfprotov6.PlanResourceChangeResponse{Diagnostics: d}, nil
			}
			return &tfprotov6.PlanResourceChangeResponse{PlannedState: req.PriorState, PlannedPrivate: req.PriorPrivate}, nil
		},
		ApplyResourceChangeFn: func(_ context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
			if d := check("apply", req.PlannedPrivate); d != nil {
				return &tfprotov6.ApplyResourceChangeResponse{Diagnostics: d}, nil
			}
			planned := toMap(req.PlannedState)
			if planned == nil {
				return &tfprotov6.ApplyResourceChangeResponse{NewState: toDynamic(nil)}, nil
			}
			planned["id"] = "example-id"
			return &tfprotov6.ApplyResourceChangeResponse{NewState: toDynamic(planned), Private: req.PlannedPrivate}, nil
		},
	}
}

// connectTPFWithServer connects a Terraform plugin Framework external client
// for mg through the given operation tracker store, as a reconcile does, and
// makes it talk to the given provider server.
func connectTPFWithServer(t *testing.T, kube client.Client, ots *OperationTrackerStore, cfg *config.Resource, mg xpresource.Managed, srv tfprotov6.ProviderServer) *terraformPluginFrameworkExternalClient {
	t.Helper()
	setupFn := func(_ context.Context, _ client.Client, _ xpresource.Managed) (terraform.Setup, error) {
		return terraform.Setup{FrameworkProvider: &mockTPFProvider{}}, nil
	}
	ec, err := NewTerraformPluginFrameworkConnector(kube, setupFn, cfg, ots, WithTerraformPluginFrameworkLogger(logTest)).Connect(context.TODO(), mg)
	if err != nil {
		t.Fatalf("cannot connect: %v", err)
	}
	n := ec.(*terraformPluginFrameworkExternalClient)
	n.server = srv
	return n
}

// patchedMetadata returns the object metadata the given merge patch changes.
// Managed resources carry it under "metadata", the fake one inline.
func patchedMetadata(t *testing.T, p client.Patch, obj client.Object) map[string]any {
	t.Helper()
	data, err := p.Data(obj)
	if err != nil {
		t.Fatalf("cannot compute the patch: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("cannot decode the patch %s: %v", data, err)
	}
	if md, ok := m["metadata"].(map[string]any); ok {
		return md
	}
	return m
}
