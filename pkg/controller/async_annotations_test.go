// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	tf "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/upjet/v2/pkg/resource/fake"
	"github.com/crossplane/upjet/v2/pkg/terraform"
)

type capturedPatch struct {
	patchType types.PatchType
	data      []byte
}

func newPatchRecordingClient(patches *[]capturedPatch, err error) *test.MockClient {
	return &test.MockClient{
		MockPatch: func(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
			if err != nil {
				return err
			}
			data, dErr := patch.Data(obj)
			if dErr != nil {
				return dErr
			}
			*patches = append(*patches, capturedPatch{
				patchType: patch.Type(),
				data:      data,
			})
			obj.SetResourceVersion("rv-patched")
			return nil
		},
	}
}

func TestPersistChangedAnnotations(t *testing.T) {
	errBoom := errors.New("boom")

	cases := map[string]struct {
		before    map[string]string
		after     map[string]string
		patchErr  error
		nilClient bool
		wantPatch map[string]any
		wantErr   bool
	}{
		"NoChanges": {
			before: map[string]string{"unchanged": "value"},
			after:  map[string]string{"unchanged": "value"},
		},
		"AddedChangedAndRemoved": {
			before: map[string]string{
				"unchanged": "value",
				"changed":   "old",
				"removed":   "gone",
			},
			after: map[string]string{
				"unchanged": "value",
				"changed":   "new",
				"added":     "value",
			},
			wantPatch: map[string]any{
				"changed": "new",
				"added":   "value",
				"removed": nil,
			},
		},
		"PatchError": {
			before:    map[string]string{},
			after:     map[string]string{"crossplane.io/external-name": "example-id"},
			patchErr:  errBoom,
			wantPatch: map[string]any{"crossplane.io/external-name": "example-id"},
			wantErr:   true,
		},
		"NilClient": {
			before:    map[string]string{},
			after:     map[string]string{"crossplane.io/external-name": "example-id"},
			nilClient: true,
			wantPatch: map[string]any{"crossplane.io/external-name": "example-id"},
			wantErr:   true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			obj := &fake.Terraformed{}
			obj.SetAnnotations(tc.after)
			obj.SetResourceVersion("rv-original")

			var patches []capturedPatch
			var kube client.Client
			if !tc.nilClient {
				kube = newPatchRecordingClient(&patches, tc.patchErr)
			}

			err := persistChangedAnnotations(context.Background(), kube, obj, tc.before)
			if tc.wantErr != (err != nil) {
				t.Fatalf("persistChangedAnnotations(...): wantErr=%v, got err=%v", tc.wantErr, err)
			}
			if tc.wantPatch == nil {
				if len(patches) != 0 {
					t.Fatalf("expected no patches, got %d", len(patches))
				}
				return
			}
			if tc.wantErr {
				return
			}
			if len(patches) != 1 {
				t.Fatalf("expected 1 patch, got %d", len(patches))
			}
			if patches[0].patchType != types.MergePatchType {
				t.Errorf("patch type: want %q, got %q", types.MergePatchType, patches[0].patchType)
			}
			var got struct {
				Metadata struct {
					Annotations map[string]any `json:"annotations"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(patches[0].data, &got); err != nil {
				t.Fatalf("cannot unmarshal patch: %v", err)
			}
			if diff := cmp.Diff(tc.wantPatch, got.Metadata.Annotations); diff != "" {
				t.Errorf("annotation patch: -want, +got:\n%s", diff)
			}
			if got := obj.GetResourceVersion(); got != "rv-patched" {
				t.Errorf("resourceVersion: want rv-patched, got %q", got)
			}
		})
	}
}

func TestAsyncTerraformPluginSDKCreatePersistsAnnotations(t *testing.T) {
	var patches []capturedPatch
	done := make(chan struct{})
	ext := prepareTerraformPluginSDKAsyncExternal(mockResource{
		ApplyFn: func(_ context.Context, _ *tf.InstanceState, _ *tf.InstanceDiff, _ interface{}) (*tf.InstanceState, diag.Diagnostics) {
			return &tf.InstanceState{ID: "example-id"}, nil
		},
	}, cfgAsync, CallbackFns{
		CreateFn: func(_ types.NamespacedName) terraform.CallbackFn {
			return func(error, context.Context) error {
				close(done)
				return nil
			}
		},
	})
	ext.kube = newPatchRecordingClient(&patches, nil)
	obj := newObjAsync()

	if _, err := ext.Create(t.Context(), obj); err != nil {
		t.Fatalf("Create(...): %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async create callback")
	}

	if len(patches) != 1 {
		t.Fatalf("expected 1 annotation patch, got %d", len(patches))
	}
	var got struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patches[0].data, &got); err != nil {
		t.Fatalf("cannot unmarshal patch: %v", err)
	}
	if diff := cmp.Diff("example-id", got.Metadata.Annotations["crossplane.io/external-name"]); diff != "" {
		t.Errorf("external-name annotation: -want, +got:\n%s", diff)
	}
}

func TestAsyncTerraformPluginFrameworkCreatePersistsAnnotations(t *testing.T) {
	var patches []capturedPatch
	done := make(chan struct{})
	obj := newBaseObject()
	ext := prepareTerraformPluginFrameworkAsyncExternal(testConfiguration{
		r:               newMockBaseTPFResource(),
		cfg:             newBaseUpjetConfig(),
		obj:             obj,
		currentStateMap: nil,
		plannedStateMap: map[string]any{"name": "example"},
		params:          map[string]any{"name": "example"},
		newStateMap:     map[string]any{"name": "example", "id": "example-id"},
	}, CallbackFns{
		CreateFn: func(_ types.NamespacedName) terraform.CallbackFn {
			return func(error, context.Context) error {
				close(done)
				return nil
			}
		},
	})
	ext.kube = newPatchRecordingClient(&patches, nil)

	if _, err := ext.Create(t.Context(), &obj); err != nil {
		t.Fatalf("Create(...): %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async create callback")
	}

	if len(patches) != 1 {
		t.Fatalf("expected 1 annotation patch, got %d", len(patches))
	}
	var got struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patches[0].data, &got); err != nil {
		t.Fatalf("cannot unmarshal patch: %v", err)
	}
	if diff := cmp.Diff("example-id", got.Metadata.Annotations["crossplane.io/external-name"]); diff != "" {
		t.Errorf("external-name annotation: -want, +got:\n%s", diff)
	}
}
