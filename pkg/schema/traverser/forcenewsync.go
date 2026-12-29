// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package traverser

import (
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/pkg/errors"
)

// forceNewSync is a visitor to sync the ForceNew flags from the Go schema to
// the JSON schema. The JSON schema exported by `terraform providers schema
// -json` does not carry ForceNew, so a provider that generates its CRDs from
// a Terraform provider built out of the JSON schema loses the information
// about which arguments cannot be changed without replacing the external
// resource. This traverser copies it from the Go schema.
type forceNewSync struct {
	NoopTraverser

	jsonSchema TFResourceSchema
}

// NewForceNewSync returns a new schema traverser capable of syncing the
// ForceNew flags from the Go schema to the specified JSON schema. This is
// needed only if the generation time and runtime schemas differ, and only for
// generating the immutable fields of the CRDs (see
// config.WithImmutableFieldsAnnotation). Resources that are missing from the
// JSON schema are skipped.
func NewForceNewSync(s TFResourceSchema) SchemaTraverser {
	return &forceNewSync{
		jsonSchema: s,
	}
}

func (f *forceNewSync) VisitSchema(s *SchemaNode) error {
	return f.sync(s.Node)
}

func (f *forceNewSync) VisitResource(r *ResourceNode) error {
	return f.sync(r.Node)
}

func (f *forceNewSync) sync(n Node) error {
	if n.Schema == nil || !n.Schema.ForceNew {
		return nil
	}
	target, ok := f.jsonSchema[n.TFName]
	if !ok || target == nil {
		return nil
	}
	return errors.Wrapf(AccessSchema(target, n.TFPath,
		func(s *schema.Schema) error {
			s.ForceNew = true
			return nil
		}), "failed to access the schema element at path %v for resource %q", n.TFPath, n.TFName)
}
