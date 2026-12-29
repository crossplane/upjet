// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	tjtypes "github.com/crossplane/upjet/v2/pkg/types"
)

func TestImmutableFieldsMarkers(t *testing.T) {
	cases := map[string]struct {
		reason  string
		version string
		gen     tjtypes.Generated
		want    string
	}{
		"None": {
			reason:  "No immutable fields means no markers, so the generated CRD does not change.",
			version: "v1beta1",
		},
		"AlwaysOnly": {
			reason:  "Immutable fields are written to one annotation whose key carries the version.",
			version: "v1beta2",
			gen: tjtypes.Generated{
				ImmutableFields: []string{"spec.forProvider.engine", "spec.forProvider.vpcConfig[*].subnetIds"},
			},
			want: "\n// +kubebuilder:metadata:annotations=\"upjet.crossplane.io/immutable-fields.v1beta2=spec.forProvider.engine,spec.forProvider.vpcConfig[*].subnetIds\"",
		},
		"Both": {
			reason:  "Conditionally immutable fields get an annotation of their own.",
			version: "v1beta1",
			gen: tjtypes.Generated{
				ImmutableFields:              []string{"spec.forProvider.name"},
				ConditionallyImmutableFields: []string{"spec.forProvider.kmsKeyId"},
			},
			want: "\n// +kubebuilder:metadata:annotations=\"upjet.crossplane.io/immutable-fields.v1beta1=spec.forProvider.name\"" +
				"\n// +kubebuilder:metadata:annotations=\"upjet.crossplane.io/conditionally-immutable-fields.v1beta1=spec.forProvider.kmsKeyId\"",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := immutableFieldsMarkers(tc.version, tc.gen)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nimmutableFieldsMarkers(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}
