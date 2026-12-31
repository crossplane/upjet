// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"
	kerrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/crossplane/upjet/v2/pkg/config"
)

const (
	errGetAdditionalConnectionDetails = "cannot get additional connection details"
	errCannotExpandWildcards          = "cannot expand wildcards"

	errFmtCannotGetValueForFieldPath       = "cannot not get a value for fieldpath %q"
	errFmtCannotGetStringForFieldPath      = "cannot not get a string for fieldpath %q"
	errFmtCannotGetSecretKeySelector       = "cannot get SecretKeySelector from xp resource for fieldpath %q"
	errFmtCannotGetSecretKeySelectorAsList = "cannot get SecretKeySelector list from xp resource for fieldpath %q"
	errFmtCannotGetSecretKeySelectorAsMap  = "cannot get SecretKeySelector map from xp resource for fieldpath %q"
	errFmtCannotGetSecretValue             = "cannot get secret value for %v"
	errFmtCannotOverrideExistingKey        = "overriding a reserved connection key (%q) is not allowed"
)

const (
	// prefixAttribute used to prefix connection detail keys for sensitive
	// Terraform attributes. We need this prefix to ensure that they are not
	// overridden by any custom connection key configured which would break
	// our ability to build tfstate back.
	prefixAttribute = "attribute."

	pluralSuffix = "s"
)

var (
	reFieldPathSpec        = regexp.MustCompile(`^spec\.(forProvider|initProvider)\.(.+)$`)
	reEndsWithIndex        = regexp.MustCompile(`\.(\d+?)$`)
	reMiddleIndex          = regexp.MustCompile(`\.(\d+?)\.`)
	reInsideThreeDotsBlock = regexp.MustCompile(`\.\.\.(.*?)\.\.\.`)
)

// SecretClient is the client to get sensitive data from kubernetes secrets
//
//go:generate go run github.com/golang/mock/mockgen -copyright_file ../../hack/boilerplate.txt -destination ./fake/mocks/mock.go -package mocks github.com/crossplane/upjet/v2/pkg/resource SecretClient
type SecretClient interface {
	GetSecretData(ctx context.Context, ref *xpv2.SecretReference) (map[string][]byte, error)
	GetSecretValue(ctx context.Context, sel xpv2.SecretKeySelector) ([]byte, error)
}

// GetConnectionDetails returns connection details including the sensitive
// Terraform attributes and additions connection details configured.
func GetConnectionDetails(attr map[string]any, tr Terraformed, cfg *config.Resource) (managed.ConnectionDetails, error) {
	conn, err := GetSensitiveAttributes(attr, tr.GetConnectionDetailsMapping())
	if err != nil {
		return nil, errors.Wrap(err, "cannot get connection details")
	}

	add, err := cfg.Sensitive.AdditionalConnectionDetailsFn(attr)
	if err != nil {
		return nil, errors.Wrap(err, errGetAdditionalConnectionDetails)
	}
	for k, v := range add {
		if _, ok := conn[k]; ok {
			// We return error if a custom key tries to override an existing
			// connection key. This is because we use connection keys to rebuild
			// the tfstate, i.e. otherwise we would lose the original value in
			// tfstate.
			// Indeed, we are prepending "attribute_" to the Terraform
			// state sensitive keys and connection keys starting with this
			// prefix are reserved and should not be used as a custom connection
			// key.
			return nil, errors.Errorf(errFmtCannotOverrideExistingKey, k)
		}
		if conn == nil {
			conn = map[string][]byte{}
		}
		conn[k] = v
	}

	return conn, nil
}

// GetSensitiveAttributes returns strings matching provided field paths in the
// input data.
// See the unit tests for examples.
func GetSensitiveAttributes(from map[string]any, mapping map[string]string) (map[string][]byte, error) { //nolint:gocyclo
	if len(mapping) == 0 {
		return nil, nil
	}
	paved := fieldpath.Pave(from)
	var vals map[string][]byte
	for tf := range mapping {
		fieldPaths, err := paved.ExpandWildcards(tf)
		if err != nil {
			if fieldpath.IsNotFound(err) {
				continue
			}
			return nil, errors.Wrap(err, errCannotExpandWildcards)
		}

		for _, fp := range fieldPaths {
			v, err := paved.GetValue(fp)
			if err != nil {
				return nil, errors.Wrapf(err, errFmtCannotGetValueForFieldPath, fp)
			}
			// Gracefully skip if v is nil which implies that this field is
			// optional and not provided.
			if v == nil {
				continue
			}

			// Note(turkenh): k8s secrets uses a strict regex to validate secret
			// keys which does not allow having brackets inside. So, we need to
			// do a conversion to be able to store as connection secret keys.
			// See https://github.com/crossplane/terrajet/pull/94 for
			// more details.
			k, err := fieldPathToSecretKey(fp)
			if err != nil {
				return nil, errors.Wrapf(err, "cannot convert fieldpath %q to secret key", fp)
			}
			if vals == nil {
				vals = map[string][]byte{}
			}
			switch s := v.(type) {
			case map[string]any:
				for i, e := range s {
					if err := setSensitiveAttributesToValuesMap(e, i, k, fp, vals); err != nil {
						return nil, err
					}
				}
			case []any:
				for i, e := range s {
					if err := setSensitiveAttributesToValuesMap(e, i, k, fp, vals); err != nil {
						return nil, err
					}
				}
			case string:
				vals[fmt.Sprintf("%s%s", prefixAttribute, k)] = []byte(s)
			default:
				return nil, errors.Errorf(errFmtCannotGetStringForFieldPath, fp)
			}
		}
	}
	return vals, nil
}

// SensitiveParameterPaths returns the Terraform attribute paths of the given
// resource whose values come from a Secret its spec references, for the
// references the spec actually declares.
//
// It walks the same mapping GetSensitiveParameters does, and expands the same
// wildcards, but reads no Secrets: it answers which attributes a Secret would
// fill, not what they would be filled with. A caller that needs to tell an
// attribute whose Secret could not be read from one the resource never
// referenced needs this, because GetSensitiveParameters deliberately tolerates
// a missing Secret and so leaves the two cases looking alike.
//
// Where a reference names a whole Secret rather than one of its keys, the
// attribute is a map whose entries are the Secret's, and those keys are not
// knowable without reading it. The parent attribute's path is returned in that
// case.
func SensitiveParameterPaths(from resource.Managed, mapping map[string]string) ([]string, error) { //nolint:gocyclo // mirrors the traversal in GetSensitiveParameters, easier to follow as a unit
	if len(mapping) == 0 {
		return nil, nil
	}
	pavedJSON, err := fieldpath.PaveObject(from)
	if err != nil {
		return nil, err
	}

	var paths []string
	seen := make(map[string]struct{}, len(mapping))
	for _, jsonPath := range mapping {
		prefixes := []string{"spec.initProvider.", "spec.forProvider."}
		jp := jsonPath
		groups := reFieldPathSpec.FindStringSubmatch(jsonPath)
		if len(groups) == 3 {
			jp = groups[2]
		} else if strings.HasPrefix(jsonPath, "status.atProvider.") {
			prefixes = []string{""}
		}

		for _, p := range prefixes {
			expanded, err := pavedJSON.ExpandWildcards(p + jp)
			if err != nil {
				return nil, errors.Wrapf(err, "cannot expand wildcard for xp resource")
			}
			for _, e := range expanded {
				v, err := pavedJSON.GetValue(e)
				if err != nil {
					return nil, errors.Wrapf(err, errFmtCannotGetValueForFieldPath, e)
				}
				// An optional reference the spec leaves out is not declared.
				if v == nil {
					continue
				}
				tfPath, err := expandedTFPath(e, mapping)
				if err != nil {
					return nil, err
				}
				if _, ok := seen[tfPath]; ok {
					// spec.forProvider and spec.initProvider can both carry a
					// reference for the same attribute, and forProvider wins.
					continue
				}
				seen[tfPath] = struct{}{}
				paths = append(paths, tfPath)
			}
		}
	}
	return paths, nil
}

// GetSensitiveParameters will collect sensitive information as terraform state
// attributes by following secret references in the spec.
func GetSensitiveParameters(ctx context.Context, client SecretClient, from resource.Managed, into map[string]any, mapping map[string]string) error {
	if len(mapping) == 0 {
		return nil
	}

	pavedJSON, err := fieldpath.PaveObject(from)
	if err != nil {
		return err
	}
	pavedTF := fieldpath.Pave(into)
	for tfPath, jsonPath := range mapping {
		prefixes := []string{"spec.initProvider.", "spec.forProvider."}
		jp := jsonPath
		groups := reFieldPathSpec.FindStringSubmatch(jsonPath)
		if len(groups) == 3 {
			jp = groups[2]
		} else if strings.HasPrefix(jsonPath, "status.atProvider.") {
			// we will not be prefixing the JSON fieldpath expression if it starts
			// with "status.atProvider" in case there is a spec.forProvider.status
			// field. If there exists a spec.forProvider.status field, then the
			// fieldpath.ExpandWildcards will complain instead of expanding the
			// fieldpath expression as an empty slice.
			prefixes = []string{""}
		}

		// Check if plaintext value already exists in Terraform state
		// This happens when AllowPlaintextValue is enabled and user provided plaintext
		existingValue, err := pavedTF.GetValue(tfPath)
		if err == nil && existingValue != nil {
			// Plaintext value exists, skip secret reference handling
			continue
		}

		// spec.forProvider secret references override the spec.initProvider
		// references.
		for _, p := range prefixes {
			if err := storeSensitiveData(ctx, client, tfPath, p+jp, pavedTF, pavedJSON, mapping, from.GetNamespace()); err != nil {
				return err
			}
		}
	}

	return nil
}

func storeSensitiveData(ctx context.Context, client SecretClient, tfPath, jsonPath string, pavedTF, pavedJSON *fieldpath.Paved, mapping map[string]string, mrNamespace string) error { //nolint:gocyclo // for better readability and not to split the logic
	jsonPathSet, err := pavedJSON.ExpandWildcards(jsonPath)
	if err != nil {
		return errors.Wrapf(err, "cannot expand wildcard for xp resource")
	}
	var sensitive []byte
	for _, expandedJSONPath := range jsonPathSet {
		v, err := pavedJSON.GetValue(expandedJSONPath)
		if err != nil {
			return errors.Wrapf(err, errFmtCannotGetValueForFieldPath, expandedJSONPath)
		}
		// ExpandWildcards call above already skips "nested" optional fields
		// as they won't be available in the data but added this as an
		// additional check here. Please note, here all path starts with
		// spec.forProvider., so, all is "nested" different from GetAttributes
		if v == nil {
			continue
		}

		switch k := v.(type) {
		case map[string]any:
			_, ok := k["key"]
			if !ok {
				// This is a special case where we have a "SecretReference" without a selected "key". This happens
				// when there is an input field of type map[string]string (or map[string]*string).
				// In this case, we need to get the entire secret data and fill it in the terraform state as a map.
				// This is the only case where we have one-to-many mapping between json and tf paths.
				ref := &xpv2.SecretReference{}
				if err = pavedJSON.GetValueInto(expandedJSONPath, ref); err != nil {
					return errors.Wrapf(err, errFmtCannotGetSecretKeySelectorAsMap, expandedJSONPath)
				}
				// namespaced MRs have local secret references
				// with secret name only, fill MR namespace.
				// no-op for cluster-scoped MRs
				if ref != nil && mrNamespace != "" {
					ref.Namespace = mrNamespace
				}
				data, err := client.GetSecretData(ctx, ref)
				// We don't want to fail if the secret is not found. Otherwise, we won't be able to delete the
				// resource if secret is deleted before. This is quite expected when both secret and resource
				// got deleted in parallel.
				if resource.IgnoreNotFound(err) != nil {
					return errors.Wrapf(err, errFmtCannotGetSecretValue, ref)
				}
				expTF, err := expandedTFPath(expandedJSONPath, mapping)
				if err != nil {
					return err
				}
				for key, value := range data {
					if err = pavedTF.SetValue(fmt.Sprintf("%s[%s]", expTF, key), string(value)); err != nil {
						return errors.Wrapf(err, "cannot set string as terraform attribute for fieldpath %q", fmt.Sprintf("%s[%s]", expTF, key))
					}
				}
				continue
			}

			sel := &xpv2.SecretKeySelector{}
			if err = pavedJSON.GetValueInto(expandedJSONPath, sel); err != nil {
				return errors.Wrapf(err, errFmtCannotGetSecretKeySelector, expandedJSONPath)
			}
			// namespaced MRs have local secret references
			// with secret name only, fill MR namespace.
			// no-op for cluster-scoped MRs
			if sel != nil && mrNamespace != "" {
				sel.Namespace = mrNamespace
			}
			sensitive, err = client.GetSecretValue(ctx, *sel)
			if resource.IgnoreNotFound(err) != nil {
				return errors.Wrapf(err, errFmtCannotGetSecretValue, sel)
			}
			if err := setSensitiveParametersWithPaved(pavedTF, expandedJSONPath, tfPath, mapping, string(sensitive)); err != nil {
				return err
			}
		case []any:
			sel := &[]xpv2.SecretKeySelector{}
			if err = pavedJSON.GetValueInto(expandedJSONPath, sel); err != nil {
				return errors.Wrapf(err, errFmtCannotGetSecretKeySelectorAsList, expandedJSONPath)
			}
			var sensitives []any
			for _, s := range *sel {
				// namespaced MRs have local secret references
				// with secret name only, fill MR namespace.
				// no-op for cluster-scoped MRs
				if mrNamespace != "" {
					s.Namespace = mrNamespace
				}
				sensitive, err = client.GetSecretValue(ctx, s)
				if resource.IgnoreNotFound(err) != nil {
					return errors.Wrapf(err, errFmtCannotGetSecretValue, sel)
				}

				// If referenced k8s secret is deleted before the MR, we pass empty string for the sensitive
				// field to be able to destroy the resource.
				if kerrors.IsNotFound(err) {
					sensitive = []byte("")
				}
				sensitives = append(sensitives, string(sensitive))
			}
			if err := setSensitiveParametersWithPaved(pavedTF, expandedJSONPath, tfPath, mapping, sensitives); err != nil {
				return err
			}
		default:
			return errors.Wrapf(err, errFmtCannotGetSecretKeySelector, expandedJSONPath)
		}
	}
	return nil
}

// GetSensitiveObservation will return sensitive information as terraform state
// attributes by reading them from connection details.
func GetSensitiveObservation(ctx context.Context, client SecretClient, from *xpv2.SecretReference, into map[string]any) error {
	if from == nil {
		// No secret reference set
		return nil
	}
	conn, err := client.GetSecretData(ctx, from)
	if kerrors.IsNotFound(err) {
		// Secret not available/created yet
		return nil
	}
	if err != nil {
		return errors.Wrapf(err, "cannot get connection secret")
	}

	paveTF := fieldpath.Pave(into)
	for k, v := range conn {
		if !strings.HasPrefix(k, prefixAttribute) {
			// this is not an attribute key (e.g. custom key), we don't put it
			// into tfstate attributes.
			continue
		}
		fp, err := secretKeyToFieldPath(strings.TrimPrefix(k, prefixAttribute))
		if err != nil {
			return errors.Wrapf(err, "cannot convert secret key %q to fieldpath", k)
		}
		if err = paveTF.SetString(fp, string(v)); err != nil {
			return errors.Wrapf(err, "cannot set sensitive string in tf attributes for fieldpath %q", fp)
		}
	}
	return nil
}

func expandedTFPath(expandedXP string, mapping map[string]string) (string, error) { //nolint:gocyclo // easier to follow as a unit
	sExp, err := fieldpath.Parse(normalizeJSONPath(expandedXP))
	if err != nil {
		return "", err
	}
	tfWildcard := ""
	for tf, xp := range mapping {
		sxp, err := fieldpath.Parse(normalizeJSONPath(xp))
		if err != nil {
			return "", err
		}
		if expandedFor(sExp, sxp) {
			tfWildcard = tf
			break
		}
	}
	if tfWildcard == "" {
		return "", errors.Errorf("cannot find corresponding fieldpath mapping for %q", expandedXP)
	}
	sTF, err := fieldpath.Parse(tfWildcard)
	if err != nil {
		return "", err
	}
	if len(sTF) == len(sExp) {
		for i, s := range sTF {
			if s.Field == "*" {
				sTF[i] = sExp[i]
			}
		}
	} else {
		sExpIndex := 0
		needToFill := len(sTF) - len(sExp)
		if needToFill < 0 {
			return "", errors.New("tf path must be longer than xp path")
		}
		filled := 0
		for i := range sTF {
			if sTF[i].Field == "*" {
				if sExpIndex >= len(sExp) {
					return "", errors.New("wrong mapping configuration, xp path is too short")
				}
				if sExp[sExpIndex].Field == "" && sExp[sExpIndex].Type == fieldpath.SegmentIndex {
					sTF[i] = sExp[sExpIndex]
				} else {
					sTF[i] = fieldpath.Segment{
						Type:  fieldpath.SegmentIndex,
						Field: "",
						Index: 0,
					}
					filled++
					continue
				}
			}
			sExpIndex++
		}
		if needToFill != filled {
			return "", errors.New("wrong mapping configuration, xp path is too short")
		}
	}

	return sTF.String(), nil
}

func expandedFor(expanded fieldpath.Segments, withWildcard fieldpath.Segments) bool {
	if len(withWildcard) != len(expanded) {
		return false
	}
	for i, w := range withWildcard {
		exp := expanded[i]
		if w.Field == "*" {
			continue
		}
		if w.Type != exp.Type {
			return false
		}
		if w.Field != exp.Field {
			return false
		}
		if w.Index != exp.Index {
			return false
		}
	}
	return true
}

func normalizeJSONPath(s string) string {
	result := s
	for _, p := range []string{"spec.forProvider.", "spec.initProvider.", "status.atProvider."} {
		result = strings.TrimPrefix(result, p)
	}
	return result
}

func secretKeyToFieldPath(s string) (string, error) {
	s1 := reInsideThreeDotsBlock.ReplaceAllString(s, "[$1]")
	s2 := reEndsWithIndex.ReplaceAllString(s1, "[$1]")
	s3 := reMiddleIndex.ReplaceAllString(s2, "[$1].")
	seg, err := fieldpath.Parse(s3)
	if err != nil {
		return "", errors.Wrapf(err, "cannot parse secret key %q as fieldpath", s3)
	}
	return seg.String(), nil
}

func fieldPathToSecretKey(s string) (string, error) {
	sg, err := fieldpath.Parse(s)
	if err != nil {
		return "", errors.Wrapf(err, "cannot parse %q as fieldpath", s)
	}

	var b strings.Builder
	for _, s := range sg {
		switch s.Type {
		case fieldpath.SegmentField:
			if strings.ContainsRune(s.Field, '.') {
				fmt.Fprintf(&b, "...%s...", s.Field)
				continue
			}
			fmt.Fprintf(&b, ".%s", s.Field)
		case fieldpath.SegmentIndex:
			fmt.Fprintf(&b, ".%d", s.Index)
		}
	}

	return strings.TrimPrefix(b.String(), "."), nil
}

func setSensitiveParametersWithPaved(pavedTF *fieldpath.Paved, expandedJSONPath, tfPath string, mapping map[string]string, sensitives any) error {
	expTF, err := expandedTFPath(expandedJSONPath, mapping)
	if err != nil {
		return err
	}
	if err = pavedTF.SetValue(expTF, sensitives); err != nil {
		return errors.Wrapf(err, "cannot set string as terraform attribute for fieldpath %q", tfPath)
	}
	return nil
}

func setSensitiveAttributesToValuesMap(e, i any, k, fp string, vals map[string][]byte) error {
	k = strings.TrimSuffix(k, pluralSuffix)
	value, ok := e.(string)
	if !ok {
		return errors.Errorf(errFmtCannotGetStringForFieldPath, fp)
	}
	vals[fmt.Sprintf("%s%s.%v", prefixAttribute, k, i)] = []byte(value)
	return nil
}
