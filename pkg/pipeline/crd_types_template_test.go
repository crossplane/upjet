// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muvaf/typewriter/pkg/wrapper"

	"github.com/crossplane/upjet/v2/pkg/pipeline/templates"
	tjtypes "github.com/crossplane/upjet/v2/pkg/types"
)

// TestCRDTypesTemplateCoreAPIsAlias verifies that crd_types.go.tmpl embeds the
// common Crossplane API types through the consolidated core/v2 package
// imported via XPCoreAPIsPackageAlias, for both cluster-scoped and
// namespaced resources.
func TestCRDTypesTemplateCoreAPIsAlias(t *testing.T) {
	tests := []struct {
		name             string
		scope            string
		specEmbeddedType string
	}{
		{
			name:             "Cluster",
			scope:            "Cluster",
			specEmbeddedType: "ClusterManagedResourceSpec",
		},
		{
			name:             "Namespaced",
			scope:            "Namespaced",
			specEmbeddedType: "ManagedResourceSpec",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crdMap := map[string]string{
				"APIVersion":         "v1beta1",
				"Group":              "example.org",
				"Kind":               "Widget",
				"MarkStorageVersion": "false",
				"MarkUnserved":       "false",
				"ForProviderType":    "WidgetParameters",
				"InitProviderType":   "WidgetInitParameters",
				"AtProviderType":     "WidgetObservation",
				"ValidationRules":    "",
				"Path":               "widgets",
				"Scope":              tt.scope,
				"Description":        "test",
			}

			file := wrapper.NewFile("example.org/v1beta1", "v1beta1", templates.CRDTypesTemplate,
				wrapper.WithGenStatement(GenStatement),
				wrapper.WithHeaderPath("../../hack/boilerplate.go.txt"))
			alias := file.Imports.UsePackage(tjtypes.PackagePathXPCoreAPIs)

			p := filepath.Join(t.TempDir(), "zz_widget_types.go")
			err := file.Write(p, map[string]any{
				"Types": "",
				"CRD":   crdMap,
				"Provider": map[string]string{
					"ShortName": "test",
				},
				"XPCoreAPIsPackageAlias": alias,
			}, 0o600)
			if err != nil {
				t.Fatalf("cannot write rendered file: %v", err)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			out := string(b)

			for _, want := range []string{
				`"github.com/crossplane/crossplane/apis/v2/core/v2"`,
				alias + tt.specEmbeddedType + " `json:\",inline\"`",
				alias + "ManagedResourceStatus `json:\",inline\"`",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("rendered CRD types file does not contain %q", want)
				}
			}
		})
	}
}
