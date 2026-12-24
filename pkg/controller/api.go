// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrl "sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/crossplane/upjet/v2/pkg/controller/handler"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
)

const (
	errGetFmt              = "cannot get resource %s/%s after an async %s"
	errUpdateStatusFmt     = "cannot update status of the resource %s/%s after an async %s"
	errReconcileRequestFmt = "cannot request the reconciliation of the resource %s/%s after an async %s"
)

// crossplane-runtime error constants
const (
	errXPReconcileCreate = "create failed"
	errXPReconcileUpdate = "update failed"
	errXPReconcileDelete = "delete failed"
)

const (
	// rateLimiterCallback backs off the requests after failed async operations.
	rateLimiterCallback = "asyncCallback"
	// rateLimiterCallbackSuccess backs off the requests after successful async
	// operations. It's separate from rateLimiterCallback so that past failures
	// don't delay the reconcile after a success.
	rateLimiterCallbackSuccess = "asyncCallbackSuccess"
)

type asyncOperation string

const (
	opCreate  asyncOperation = "create"
	opUpdate  asyncOperation = "update"
	opDestroy asyncOperation = "destroy"
)

var _ CallbackProvider = &APICallbacks{}

// APISecretClient is a client for getting k8s secrets
type APISecretClient struct {
	kube client.Client
}

// GetSecretData gets and returns data for the referenced secret
func (a *APISecretClient) GetSecretData(ctx context.Context, ref *xpv2.SecretReference) (map[string][]byte, error) {
	secret := &v1.Secret{}
	if err := a.kube.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
		return nil, err
	}
	return secret.Data, nil
}

// GetSecretValue gets and returns value for key of the referenced secret
func (a *APISecretClient) GetSecretValue(ctx context.Context, sel xpv2.SecretKeySelector) ([]byte, error) {
	d, err := a.GetSecretData(ctx, &sel.SecretReference)
	if err != nil {
		return nil, errors.Wrap(err, "cannot get secret data")
	}
	return d[sel.Key], err
}

// APICallbacksOption represents a configurable option for the APICallbacks
type APICallbacksOption func(callbacks *APICallbacks)

// WithEventHandler sets the EventHandler for the APICallbacks so that
// the APICallbacks instance can requeue reconcile requests in the
// context of the asynchronous operations.
func WithEventHandler(e *handler.EventHandler) APICallbacksOption {
	return func(callbacks *APICallbacks) {
		callbacks.eventHandler = e
	}
}

// WithStatusUpdates sets whether the LastAsyncOperation status condition
// is enabled. If set to false, APICallbacks will not use the
// LastAsyncOperation status condition for reporting ongoing async
// operations or errors. Error conditions will still be reported
// as usual in the `Synced` status condition.
func WithStatusUpdates(enabled bool) APICallbacksOption {
	return func(callbacks *APICallbacks) {
		callbacks.enableStatusUpdates = enabled
	}
}

// NewAPICallbacks returns a new APICallbacks.
func NewAPICallbacks(m ctrl.Manager, of xpresource.ManagedKind, opts ...APICallbacksOption) *APICallbacks {
	nt := func() resource.Terraformed {
		return xpresource.MustCreateObject(schema.GroupVersionKind(of), m.GetScheme()).(resource.Terraformed)
	}
	cb := &APICallbacks{
		kube:           m.GetClient(),
		newTerraformed: nt,
		// the default behavior is to use the LastAsyncOperation
		// status condition for backwards compatibility.
		enableStatusUpdates: true,
	}
	for _, o := range opts {
		o(cb)
	}
	if cb.eventHandler != nil {
		// The event handler's default rate limiter can be shared with the
		// controller's workqueue, which resets it after each successful
		// reconcile. Reconciles of a resource that never converges are
		// successful, so with that rate limiter the backoff wouldn't grow.
		cb.eventHandler.SetRateLimiter(rateLimiterCallbackSuccess, workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	}
	return cb
}

// APICallbacks providers callbacks that work on API resources.
type APICallbacks struct {
	eventHandler *handler.EventHandler

	kube                client.Client
	newTerraformed      func() resource.Terraformed
	enableStatusUpdates bool
}

func (ac *APICallbacks) callbackFn(nn types.NamespacedName, op asyncOperation, requestReconcile bool) terraform.CallbackFn { //nolint:gocyclo // for better readability
	return func(err error, ctx context.Context) error {
		tr := ac.newTerraformed()
		if kErr := ac.kube.Get(ctx, nn, tr); kErr != nil {
			return errors.Wrapf(kErr, errGetFmt, tr.GetObjectKind().GroupVersionKind().String(), nn, op)
		}
		// For the no-fork architecture, we will need to be able to report
		// reconciliation errors. The proper place is the `Synced`
		// status condition but we need changes in the managed reconciler
		// to do so. So we keep the `LastAsyncOperation` condition.
		// TODO: move this to the `Synced` condition.
		tr.SetConditions(resource.LastAsyncOperationCondition(err))
		if err != nil {
			wrapMsg := ""
			switch op {
			case opCreate:
				wrapMsg = errXPReconcileCreate
			case opUpdate:
				wrapMsg = errXPReconcileUpdate
			case opDestroy:
				wrapMsg = errXPReconcileDelete
			}
			tr.SetConditions(xpv2.ReconcileError(errors.Wrap(err, wrapMsg)))
		} else {
			tr.SetConditions(xpv2.ReconcileSuccess())
		}
		if ac.enableStatusUpdates {
			tr.SetConditions(resource.AsyncOperationFinishedCondition())
		}
		uErr := errors.Wrapf(ac.kube.Status().Update(ctx, tr), errUpdateStatusFmt, tr.GetObjectKind().GroupVersionKind().String(), nn, op)
		if ac.eventHandler != nil && requestReconcile {
			// A successful operation doesn't mean that the resource has
			// converged, so the backoffs are only reset by
			// forgetCallbackBackoffs when an observation shows it has.
			rateLimiter := rateLimiterCallbackSuccess
			if err != nil {
				rateLimiter = rateLimiterCallback
			}
			// TODO: use the errors.Join from
			// github.com/crossplane/crossplane-runtime.
			if ok := ac.eventHandler.RequestReconcile(rateLimiter, nn, nil); !ok {
				return errors.Errorf(errReconcileRequestFmt, tr.GetObjectKind().GroupVersionKind().String(), nn, op)
			}
		}
		return uErr
	}
}

// forgetCallbackBackoffs resets the backoffs of the reconcile requests made by
// the async callbacks if the observation shows that the resource has converged:
// it's up-to-date, or it's deleted and no longer exists.
func forgetCallbackBackoffs(e *handler.EventHandler, mg xpresource.Managed, o managed.ExternalObservation) {
	converged := o.ResourceExists && o.ResourceUpToDate
	if meta.WasDeleted(mg) {
		converged = !o.ResourceExists
	}
	if e == nil || !converged {
		return
	}
	name := types.NamespacedName{
		Namespace: mg.GetNamespace(),
		Name:      mg.GetName(),
	}
	e.Forget(rateLimiterCallback, name)
	e.Forget(rateLimiterCallbackSuccess, name)
}

// Create makes sure the error is saved in async operation condition.
func (ac *APICallbacks) Create(name types.NamespacedName, requestReconcile bool) terraform.CallbackFn {
	// request will be requeued although the managed reconciler already
	// requeues with exponential back-off during the creation phase
	// because the upjet external client returns ResourceExists &
	// ResourceUpToDate both set to true, if an async operation is
	// in-progress immediately following a Create call. This will
	// delay a reobservation of the resource (while being created)
	// for the poll period.
	return ac.callbackFn(name, opCreate, requestReconcile)
}

// Update makes sure the error is saved in async operation condition.
func (ac *APICallbacks) Update(name types.NamespacedName, requestReconcile bool) terraform.CallbackFn {
	return ac.callbackFn(name, opUpdate, requestReconcile)
}

// Destroy makes sure the error is saved in async operation condition.
func (ac *APICallbacks) Destroy(name types.NamespacedName, requestReconcile bool) terraform.CallbackFn {
	// request will be requeued although the managed reconciler requeues
	// with exponential back-off during the deletion phase because
	// during the async deletion operation, external client's
	// observe just returns success to the managed reconciler.
	return ac.callbackFn(name, opDestroy, requestReconcile)
}
