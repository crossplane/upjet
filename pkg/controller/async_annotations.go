// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"maps"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
)

// persistChangedAnnotations persists annotations changed on mg compared to
// before. It patches only changed annotation keys and a copy of mg so the API
// server response does not overwrite in-memory status or spec changes.
func persistChangedAnnotations(ctx context.Context, kube client.Client, mg xpresource.Managed, before map[string]string) error {
	after := mg.GetAnnotations()
	patch := make(map[string]any)

	for k, v := range after {
		if before[k] != v {
			patch[k] = v
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			patch[k] = nil
		}
	}
	if len(patch) == 0 {
		return nil
	}
	if kube == nil {
		return errors.New("cannot persist changed annotations: no Kubernetes client configured")
	}

	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": patch,
		},
	})
	if err != nil {
		return errors.Wrap(err, "cannot marshal annotation patch")
	}

	target := mg.DeepCopyObject().(client.Object)
	if err := kube.Patch(ctx, target, client.RawPatch(types.MergePatchType, data)); err != nil {
		return errors.Wrap(err, "cannot patch changed annotations")
	}

	// Keep the new resourceVersion so the managed reconciler's subsequent
	// status update does not conflict with this annotation patch.
	if rv := target.GetResourceVersion(); rv != "" {
		mg.SetResourceVersion(rv)
	}
	return nil
}

func cloneAnnotations(mg xpresource.Managed) map[string]string {
	return maps.Clone(mg.GetAnnotations())
}
