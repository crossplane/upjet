// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package terraform

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpfake "github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	testingexec "k8s.io/utils/exec/testing"
	"k8s.io/utils/ptr"

	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource/fake"
)

func newTestResource(opts ...config.ResourceOption) *config.Resource {
	return config.DefaultResource("upjet_resource", &schema.Resource{
		Schema: map[string]*schema.Schema{
			"id": {Type: schema.TypeString},
		},
	}, nil, nil, opts...)
}

func newTestTerraformed(uid types.UID) *fake.LegacyTerraformed {
	return &fake.LegacyTerraformed{
		LegacyManaged: xpfake.LegacyManaged{
			ObjectMeta: metav1.ObjectMeta{
				UID: uid,
				Annotations: map[string]string{
					resource.AnnotationKeyPrivateRawAttribute: "{}",
					meta.AnnotationKeyExternalName:            "my-external-name",
				},
			},
		},
		Parameterizable: fake.Parameterizable{Parameters: map[string]any{
			"param": "val",
		}},
		Observable: fake.Observable{Observation: map[string]any{}},
	}
}

func newTestWorkspaceStore() *WorkspaceStore {
	ws := NewWorkspaceStore(
		logging.NewNopLogger(),
		WithDisableInit(true),
	)
	ws.executor = &testingexec.FakeExec{DisableScripts: true}
	return ws
}

var testSetup = Setup{
	Requirement: ProviderRequirement{
		Source:  "hashicorp/test",
		Version: "1.0.0",
	},
}

func TestWorkspaceStoreGetImportIDFn(t *testing.T) {
	errBoom := errors.New("boom")

	type args struct {
		cfg *config.Resource
	}
	type want struct {
		terraformID string
		err         error
	}

	cases := map[string]struct {
		reason string
		args
		want
	}{
		"GetImportIDFnNil_FallsBackToGetIDFn": {
			reason: "When GetImportIDFn is nil, terraformID should equal the result of GetIDFn (backward compatibility).",
			args: args{
				cfg: newTestResource(func(r *config.Resource) {
					r.ExternalName.GetIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "state-id-from-getid", nil
					}
					r.ExternalName.GetImportIDFn = nil
				}),
			},
			want: want{
				terraformID: "state-id-from-getid",
			},
		},
		"GetImportIDFnSet_UsedForTerraformID": {
			reason: "When GetImportIDFn is set, terraformID should equal its result, not GetIDFn's.",
			args: args{
				cfg: newTestResource(func(r *config.Resource) {
					r.ExternalName.GetIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "state-id", nil
					}
					r.ExternalName.GetImportIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "import-id", nil
					}
				}),
			},
			want: want{
				terraformID: "import-id",
			},
		},
		"GetImportIDFnError_Propagated": {
			reason: "When GetImportIDFn returns an error, it should be propagated.",
			args: args{
				cfg: newTestResource(func(r *config.Resource) {
					r.ExternalName.GetIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "state-id", nil
					}
					r.ExternalName.GetImportIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "", errBoom
					}
				}),
			},
			want: want{
				err: errors.Wrap(errBoom, errGetID),
			},
		},
		"GetIDFnError_Propagated": {
			reason: "When GetIDFn returns an error, GetImportIDFn is never reached.",
			args: args{
				cfg: newTestResource(func(r *config.Resource) {
					r.ExternalName.GetIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "", errBoom
					}
					r.ExternalName.GetImportIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
						return "import-id", nil
					}
				}),
			},
			want: want{
				err: errors.Wrap(errBoom, errGetID),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ws := newTestWorkspaceStore()
			uid := types.UID("test-importid-" + name)
			tr := newTestTerraformed(uid)
			defer func() {
				_ = os.RemoveAll(filepath.Join(os.TempDir(), string(uid)))
			}()

			w, err := ws.Workspace(context.Background(), nil, tr, testSetup, tc.args.cfg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Fatalf("\n%s\nWorkspace(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			if tc.want.err != nil {
				return
			}
			if diff := cmp.Diff(tc.want.terraformID, w.terraformID); diff != "" {
				t.Errorf("\n%s\nWorkspace(...): -want terraformID, +got terraformID:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestWorkspaceStoreGetImportIDFnStateVsTerraformID(t *testing.T) {
	ws := newTestWorkspaceStore()

	cfg := newTestResource(func(r *config.Resource) {
		r.ExternalName.GetIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
			return "state-id-for-tfstate", nil
		}
		r.ExternalName.GetImportIDFn = func(_ context.Context, _ string, _ map[string]any, _ map[string]any) (string, error) {
			return "import-id-for-terraform", nil
		}
	})

	uid := types.UID("test-importid-state-vs-import")
	tr := newTestTerraformed(uid)
	defer func() {
		_ = os.RemoveAll(filepath.Join(os.TempDir(), string(uid)))
	}()

	_, err := ws.Workspace(context.Background(), nil, tr, testSetup, cfg)
	if err != nil {
		t.Fatalf("Workspace(...): unexpected error: %v", err)
	}

	wsDir := filepath.Join(os.TempDir(), string(uid))
	stateBytes, err := os.ReadFile(filepath.Join(wsDir, "terraform.tfstate"))
	if err != nil {
		t.Fatalf("cannot read terraform.tfstate: %v", err)
	}

	stateStr := string(stateBytes)
	if !strings.Contains(stateStr, "state-id-for-tfstate") {
		t.Errorf("terraform.tfstate should contain state ID 'state-id-for-tfstate', got:\n%s", stateStr)
	}
	if strings.Contains(stateStr, "import-id-for-terraform") {
		t.Errorf("terraform.tfstate should NOT contain import ID 'import-id-for-terraform', got:\n%s", stateStr)
	}
}

// filterTestRegion is embedded in filterTestCredentials, so its field is
// promoted into the credentials object in main.tf.json.
type filterTestRegion struct {
	Region string `json:"region"`
}

type filterTestKey struct {
	Key string `json:"key"`
}

type filterTestCredentials struct {
	filterTestRegion
	Token  string         `json:"token"`
	Nested filterTestKey  `json:"nested"`
	Ptr    *filterTestKey `json:"ptr"`
	Hidden string         `json:"-"`
	hidden string
}

// filterTestRef is a string that main.tf.json holds in another form.
type filterTestRef string

func (r filterTestRef) MarshalJSON() ([]byte, error) {
	return json.Marshal("vault:" + string(r))
}

// filterTestOctet is a defined byte type, as a provider may use one.
type filterTestOctet uint8

// filterTestEmbedded is unexported but embedded, so its exported field is
// still promoted into main.tf.json.
type filterTestEmbedded struct {
	Account string `json:"account"`
}

type filterTestWithEmbedded struct {
	filterTestEmbedded
}

func TestFilterSensitiveInformation(t *testing.T) {
	type args struct {
		configuration ProviderConfiguration
		out           string
	}
	cases := map[string]struct {
		reason string
		args   args
		want   string
	}{
		"TopLevelString": {
			reason: "Top-level string values of the provider configuration should be redacted.",
			args: args{
				configuration: ProviderConfiguration{"token": "fake-token"},
				out:           `{"provider":{"example":{"token":"fake-token"}}}`,
			},
			want: `{"provider":{"example":{"token":"REDACTED"}}}`,
		},
		"StringsInListOfObjects": {
			reason: "String values in a list of nested blocks, e.g. credentials under a list, should be redacted.",
			args: args{
				configuration: ProviderConfiguration{
					"domain": "api.example.com",
					"system_api": []any{
						map[string]any{"audience": "https://api.example.com", "key": "fake-private-key", "user": "fake-user"},
					},
				},
				out: `{"provider":{"example":{"domain":"api.example.com","system_api":[{"audience":"https://api.example.com","key":"fake-private-key","user":"fake-user"}]}}}`,
			},
			want: `{"provider":{"example":{"domain":"REDACTED","system_api":[{"audience":"REDACTED","key":"REDACTED","user":"REDACTED"}]}}}`,
		},
		"StringsInMap": {
			reason: "String values in a nested map, e.g. request headers, should be redacted.",
			args: args{
				configuration: ProviderConfiguration{
					"headers": map[string]any{"Authorization": "Bearer fake-token"},
				},
				out: `{"provider":{"example":{"headers":{"Authorization":"Bearer fake-token"}}}}`,
			},
			want: `{"provider":{"example":{"headers":{"Authorization":"REDACTED"}}}}`,
		},
		"TypedValues": {
			reason: "String values in typed slices, typed maps and pointers should be redacted.",
			args: args{
				configuration: ProviderConfiguration{
					"scopes":  []string{"fake-scope"},
					"headers": map[string]string{"X-Api-Key": "fake-api-key"},
					"secret":  ptr.To("fake-secret"),
				},
				out: "fake-scope fake-api-key fake-secret",
			},
			want: "REDACTED REDACTED REDACTED",
		},
		"NonStringAndEmptyValues": {
			reason: "Non-string and empty values should not alter the output.",
			args: args{
				configuration: ProviderConfiguration{
					"insecure": true,
					"port":     443,
					"empty":    "",
					"nested":   []any{map[string]any{"enabled": false, "name": ""}},
				},
				out: `{"provider":{"example":{"insecure":true,"port":443}}}`,
			},
			want: `{"provider":{"example":{"insecure":true,"port":443}}}`,
		},
		"SubstringOfAnotherValue": {
			reason: "A value that is a substring of another one should not leave the rest of the longer value behind.",
			args: args{
				configuration: ProviderConfiguration{
					"user":  "fake",
					"creds": []any{map[string]any{"key": "fake-private-key"}},
				},
				out: "user fake, key fake-private-key",
			},
			want: "user REDACTED, key REDACTED",
		},
		"SubstringOfRedactionMarker": {
			reason: "A value that is a substring of the redaction marker should not be redacted inside markers inserted for other values.",
			args: args{
				configuration: ProviderConfiguration{
					"key":    "fake-private-key",
					"region": "A",
				},
				out: "key fake-private-key, region A",
			},
			want: "key REDACTED, region REDACTED",
		},
		"PrefixOfAnotherValue": {
			reason: "A value that is a prefix of another one should not leave the rest of the longer value behind.",
			args: args{
				configuration: ProviderConfiguration{
					"user":  "fake",
					"token": "fake-token",
				},
				out: "fake-token",
			},
			want: "REDACTED",
		},
		"CrossingOverlap": {
			reason: "A value whose match starts earlier and ends inside another value should not leave the rest of that value behind.",
			args: args{
				configuration: ProviderConfiguration{
					"token":   "fake-secret",
					"headers": map[string]string{"X-Prefix": "Bearer f"},
				},
				out: "Authorization: Bearer fake-secret",
			},
			want: "Authorization: REDACTED",
		},
		"StructFields": {
			reason: "Struct fields that main.tf.json holds, including nested, pointed-to and embedded ones, should be redacted; fields it leaves out should not.",
			args: args{
				configuration: ProviderConfiguration{
					"credentials": filterTestCredentials{
						filterTestRegion: filterTestRegion{Region: "fake-region"},
						Token:            "fake-struct-token",
						Nested:           filterTestKey{Key: "fake-nested-key"},
						Ptr:              &filterTestKey{Key: "fake-pointed-key"},
						Hidden:           "fake-hidden",
						hidden:           "fake-unexported",
					},
				},
				out: `{"credentials":{"region":"fake-region","token":"fake-struct-token","nested":{"key":"fake-nested-key"},"ptr":{"key":"fake-pointed-key"}}} fake-hidden fake-unexported`,
			},
			want: `{"credentials":{"region":"REDACTED","token":"REDACTED","nested":{"key":"REDACTED"},"ptr":{"key":"REDACTED"}}} fake-hidden fake-unexported`,
		},
		"ByteSlice": {
			reason: "A []byte value should be redacted raw and in the base64 form main.tf.json holds it in.",
			args: args{
				configuration: ProviderConfiguration{
					"certificate": []byte("fake-certificate"),
					"nested":      []any{map[string]any{"key": []byte("fake-nested-bytes")}},
				},
				out: "fake-certificate ZmFrZS1jZXJ0aWZpY2F0ZQ== fake-nested-bytes ZmFrZS1uZXN0ZWQtYnl0ZXM=",
			},
			want: "REDACTED REDACTED REDACTED REDACTED",
		},
		"ByteArray": {
			reason: "A byte array value should be redacted as the string it holds.",
			args: args{
				configuration: ProviderConfiguration{"pin": [11]byte([]byte("fake-pinned"))},
				out:           "pin fake-pinned",
			},
			want: "pin REDACTED",
		},
		"OwnJSONEncoding": {
			reason: "A value with its own JSON encoding should be redacted raw and in the form main.tf.json holds it in.",
			args: args{
				configuration: ProviderConfiguration{"ref": filterTestRef("fake-reference")},
				out:           `fake-reference {"ref":"vault:fake-reference"}`,
			},
			want: `REDACTED {"ref":"REDACTED"}`,
		},
		"RawJSON": {
			reason: "A json.RawMessage value should be redacted as main.tf.json holds it, and so should the strings inside it.",
			args: args{
				configuration: ProviderConfiguration{"extra": json.RawMessage(`{"token":"fake-raw-token"}`)},
				out:           `{"extra":{"token":"fake-raw-token"}} token fake-raw-token`,
			},
			want: `{"extra":REDACTED} token REDACTED`,
		},
		"DefinedByteElements": {
			reason: "Slices and arrays of a defined byte type, including empty ones, should be redacted as strings without panicking.",
			args: args{
				configuration: ProviderConfiguration{
					"slice": []filterTestOctet{'f', 'a', 'k', 'e', '-', 'o', 'c', 't', 'e', 't', 's'},
					"array": [9]filterTestOctet{'f', 'a', 'k', 'e', '-', 'p', 'a', 'i', 'r'},
					"empty": []filterTestOctet{},
				},
				out: "fake-octets fake-pair",
			},
			want: "REDACTED REDACTED",
		},
		"StructFieldsWithoutJSONForm": {
			reason: "Struct fields should be redacted even when the configuration has no main.tf.json form, e.g. because a value cannot be encoded.",
			args: args{
				configuration: ProviderConfiguration{
					"credentials": filterTestCredentials{Token: "fake-struct-token"},
					"events":      make(chan int),
				},
				out: "token fake-struct-token",
			},
			want: "token REDACTED",
		},
		"OutOfRangeNumber": {
			reason: "A number that does not fit a float64 should not stop the main.tf.json form from being collected.",
			args: args{
				configuration: ProviderConfiguration{
					"certificate": []byte("fake-certificate"),
					"limit":       json.Number("1e999"),
				},
				out: `{"certificate":"ZmFrZS1jZXJ0aWZpY2F0ZQ==","limit":1e999}`,
			},
			want: `{"certificate":"REDACTED","limit":REDACTED}`,
		},
		"EmbeddedUnexportedStruct": {
			reason: "Fields promoted from an unexported embedded struct reach main.tf.json and should be redacted.",
			args: args{
				configuration: ProviderConfiguration{
					"identity": filterTestWithEmbedded{filterTestEmbedded: filterTestEmbedded{Account: "fake-account"}},
				},
				out: `{"identity":{"account":"fake-account"}}`,
			},
			want: `{"identity":{"account":"REDACTED"}}`,
		},
		"NilValues": {
			reason: "Nil maps, slices, pointers and interfaces should not alter the output or panic.",
			args: args{
				configuration: ProviderConfiguration{
					"map":     map[string]string(nil),
					"slice":   []string(nil),
					"pointer": (*filterTestKey)(nil),
					"any":     nil,
					"struct":  filterTestCredentials{},
				},
				out: "unchanged",
			},
			want: "unchanged",
		},
		"RepeatedValue": {
			reason: "Every occurrence of a value should be redacted.",
			args: args{
				configuration: ProviderConfiguration{"token": "fake-token"},
				out:           "fake-token, fake-token",
			},
			want: "REDACTED, REDACTED",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := Setup{Configuration: tc.args.configuration}.filterSensitiveInformation(tc.args.out)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nfilterSensitiveInformation(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}
