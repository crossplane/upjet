// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpfake "github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	tf "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/controller/handler"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource/fake"
	"github.com/crossplane/upjet/v2/pkg/terraform"
)

// delayRecorder is a workqueue that records the delays of the requests added
// with AddAfter.
type delayRecorder struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	delays []time.Duration
}

func (q *delayRecorder) Len() int              { return 0 }
func (q *delayRecorder) Add(reconcile.Request) {}
func (q *delayRecorder) AddAfter(_ reconcile.Request, d time.Duration) {
	q.delays = append(q.delays, d)
}

// newRecordedEventHandler returns an event handler that queues its requests to
// the returned recorder.
func newRecordedEventHandler() (*handler.EventHandler, *delayRecorder) {
	q := &delayRecorder{}
	eh := handler.NewEventHandler(handler.WithLogger(logTest))
	eh.Create(context.Background(), event.CreateEvent{Object: &fake.Terraformed{}}, q)
	return eh, q
}

func TestAPICallbacksBackoff(t *testing.T) {
	nn := types.NamespacedName{Name: "name"}
	ms := time.Millisecond
	cases := map[string]struct {
		reason string
		// errs are the results of consecutive async operations.
		errs []error
		want []time.Duration
	}{
		"ConsecutiveSuccesses": {
			reason: "Successful operations on a resource that isn't observed to be up-to-date must back off.",
			errs:   []error{nil, nil, nil, nil},
			want:   []time.Duration{5 * ms, 10 * ms, 20 * ms, 40 * ms},
		},
		"SuccessAfterFailures": {
			reason: "The backoff of failed operations must not delay the reconcile after a successful one.",
			errs:   []error{errBoom, errBoom, errBoom, nil},
			want:   []time.Duration{5 * ms, 10 * ms, 20 * ms, 5 * ms},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			eh, q := newRecordedEventHandler()
			ac := NewAPICallbacks(okManager(), xpresource.ManagedKind(xpfake.GVK(&fake.Terraformed{})), WithEventHandler(eh))
			for _, err := range tc.errs {
				if cErr := ac.Update(nn, true)(err, t.Context()); cErr != nil {
					t.Fatalf("\n%s\nUpdate(...): unexpected error: %v", tc.reason, cErr)
				}
			}
			if diff := cmp.Diff(tc.want, q.delays); diff != "" {
				t.Errorf("\n%s\nRequeue delays: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestForgetCallbackBackoffs(t *testing.T) {
	deleted := metav1.Now()
	cases := map[string]struct {
		reason    string
		deletedAt *metav1.Time
		o         managed.ExternalObservation
		want      bool
	}{
		"UpToDate": {
			reason: "An up-to-date resource has converged.",
			o:      managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true},
			want:   true,
		},
		"NotUpToDate": {
			reason: "A resource that needs another update hasn't converged.",
			o:      managed.ExternalObservation{ResourceExists: true},
		},
		"NotFound": {
			reason: "A resource that isn't found after it was created hasn't converged.",
			o:      managed.ExternalObservation{},
		},
		"DeletedAndGone": {
			reason:    "A deleted resource that no longer exists has converged.",
			deletedAt: &deleted,
			o:         managed.ExternalObservation{},
			want:      true,
		},
		"DeletedButExists": {
			reason:    "A deleted resource that still exists hasn't converged, even if it's up-to-date.",
			deletedAt: &deleted,
			o:         managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			eh, q := newRecordedEventHandler()
			mg := &fake.Terraformed{}
			mg.SetName("name")
			mg.SetDeletionTimestamp(tc.deletedAt)
			nn := types.NamespacedName{Name: "name"}

			want := make([]time.Duration, 0, 4)
			for _, rl := range []string{rateLimiterCallback, rateLimiterCallbackSuccess} {
				eh.RequestReconcile(rl, nn, nil)
				want = append(want, 5*time.Millisecond)
			}
			forgetCallbackBackoffs(eh, mg, tc.o)
			next := 10 * time.Millisecond
			if tc.want {
				next = 5 * time.Millisecond
			}
			for _, rl := range []string{rateLimiterCallback, rateLimiterCallbackSuccess} {
				eh.RequestReconcile(rl, nn, nil)
				want = append(want, next)
			}
			if diff := cmp.Diff(want, q.delays); diff != "" {
				t.Errorf("\n%s\nRequeue delays: -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// TestObserveResetsCallbackBackoffs checks that the external clients reset the
// backoffs only when they observe an up-to-date resource.
func TestObserveResetsCallbackBackoffs(t *testing.T) {
	nn := types.NamespacedName{Name: "example"}
	type observeFn func(t *testing.T, eh *handler.EventHandler, name string) (managed.ExternalObservation, error)
	cases := map[string]observeFn{
		"TerraformPluginSDK": func(t *testing.T, eh *handler.EventHandler, name string) (managed.ExternalObservation, error) {
			e := prepareTerraformPluginSDKAsyncExternal(mockResource{
				RefreshWithoutUpgradeFn: func(context.Context, *tf.InstanceState, interface{}) (*tf.InstanceState, diag.Diagnostics) {
					return &tf.InstanceState{ID: "example-id", Attributes: map[string]string{"name": name}}, nil
				},
			}, cfgAsync, CallbackFns{})
			e.eventHandler = eh
			mg := newObjAsync()
			mg.SetName(nn.Name)
			return e.Observe(t.Context(), mg)
		},
		"TerraformPluginFramework": func(t *testing.T, eh *handler.EventHandler, name string) (managed.ExternalObservation, error) {
			desired := map[string]any{"id": "example-id", "name": "example"}
			e := prepareTerraformPluginFrameworkAsyncExternal(testConfiguration{
				r:               newMockBaseTPFResource(),
				cfg:             newBaseUpjetConfig(),
				obj:             newBaseObject(),
				params:          desired,
				currentStateMap: map[string]any{"id": "example-id", "name": name},
				plannedStateMap: desired,
			}, CallbackFns{})
			e.eventHandler = eh
			mg := newBaseObject()
			mg.SetName(nn.Name)
			return e.Observe(t.Context(), &mg)
		},
		"TerraformCLI": func(t *testing.T, eh *handler.EventHandler, name string) (managed.ExternalObservation, error) {
			e := &external{
				workspace: WorkspaceFns{
					RefreshFn: func(context.Context) (terraform.RefreshResult, error) {
						return terraform.RefreshResult{Exists: true, State: exampleState}, nil
					},
					PlanFn: func(context.Context) (terraform.PlanResult, error) {
						return terraform.PlanResult{Exists: true, UpToDate: name == "example"}, nil
					},
				},
				config:       config.DefaultResource("upjet_resource", nil, nil, nil),
				eventHandler: eh,
				logger:       logTest,
			}
			mg := &fake.Terraformed{}
			mg.SetName(nn.Name)
			mg.SetAnnotations(map[string]string{
				resource.AnnotationKeyPrivateRawAttribute: string(exampleState.GetPrivateRaw()),
				meta.AnnotationKeyExternalName:            "some-id",
			})
			mg.SetManagementPolicies(xpv2.ManagementPolicies{xpv2.ManagementActionAll})
			mg.SetConditions(xpv2.Available())
			return e.Observe(t.Context(), mg)
		},
	}
	for name, observe := range cases {
		t.Run(name, func(t *testing.T) {
			eh, q := newRecordedEventHandler()
			ac := NewAPICallbacks(okManager(), xpresource.ManagedKind(xpfake.GVK(&fake.Terraformed{})), WithEventHandler(eh))
			// The resource is out of date after the first two updates.
			for _, observed := range []string{"changed", "changed", "example", "example"} {
				if err := ac.Update(nn, true)(nil, t.Context()); err != nil {
					t.Fatalf("Update(...): unexpected error: %v", err)
				}
				o, err := observe(t, eh, observed)
				if err != nil {
					t.Fatalf("Observe(...): unexpected error: %v", err)
				}
				if want := observed == "example"; o.ResourceUpToDate != want {
					t.Fatalf("Observe(...): want ResourceUpToDate %t, got %t", want, o.ResourceUpToDate)
				}
			}
			ms := time.Millisecond
			if diff := cmp.Diff([]time.Duration{5 * ms, 10 * ms, 20 * ms, 5 * ms}, q.delays); diff != "" {
				t.Errorf("Requeue delays: -want, +got:\n%s", diff)
			}
		})
	}
}
