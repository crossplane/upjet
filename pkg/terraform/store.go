// SPDX-FileCopyrightText: 2023 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

package terraform

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/mitchellh/go-ps"
	"github.com/pkg/errors"
	"github.com/spf13/afero"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/metrics"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource/json"
)

const (
	errGetID = "cannot get id"
)

// SetupFn is a function that returns Terraform setup which contains
// provider requirement, configuration and Terraform version.
type SetupFn func(ctx context.Context, client client.Client, mg xpresource.Managed) (Setup, error)

// ProviderRequirement holds values for the Terraform HCL setup requirements
type ProviderRequirement struct {
	// Source of the provider. An example value is "hashicorp/aws".
	Source string

	// Version of the provider. An example value is "4.0"
	Version string

	// Registry of the provider. An example value is `provider["registry.terraform.io/%s"]`
	Registry string

	// LocalName is the local name used for the provider in the Terraform
	// configuration. If not set, it defaults to the last segment of Source.
	// This is useful for providers where the resource prefix doesn't match
	// the provider source name (e.g., port-labs/port-labs uses port_ prefix).
	LocalName string
}

// ProviderConfiguration holds the setup configuration body
type ProviderConfiguration map[string]any

// ToProviderHandle converts a provider configuration to a handle
// for the provider scheduler.
func (pc ProviderConfiguration) ToProviderHandle() (ProviderHandle, error) {
	h := strings.Join(getSortedKeyValuePairs("", pc), ",")
	hash := sha256.New()
	if _, err := hash.Write([]byte(h)); err != nil {
		return InvalidProviderHandle, errors.Wrap(err, "cannot convert provider configuration to scheduler handle")
	}
	return ProviderHandle(fmt.Sprintf("%x", hash.Sum(nil))), nil
}

func getSortedKeyValuePairs(parent string, m map[string]any) []string {
	result := make([]string, 0, len(m))
	sortedKeys := make([]string, 0, len(m))
	for k := range m {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)
	for _, k := range sortedKeys {
		v := m[k]
		switch t := v.(type) {
		case []string:
			result = append(result, fmt.Sprintf("%q:%q", parent+k, strings.Join(t, ",")))
		case map[string]any:
			result = append(result, getSortedKeyValuePairs(parent+k+".", t)...)
		case []map[string]any:
			cArr := make([]string, 0, len(t))
			for i, e := range t {
				cArr = append(cArr, getSortedKeyValuePairs(fmt.Sprintf("%s%s[%d].", parent, k, i), e)...)
			}
			result = append(result, fmt.Sprintf("%q:%q", parent+k, strings.Join(cArr, ",")))
		case *string:
			if t != nil {
				result = append(result, fmt.Sprintf("%q:%q", parent+k, *t))
			}
		default:
			result = append(result, fmt.Sprintf("%q:%q", parent+k, t))
		}
	}
	return result
}

// Setup holds values for the Terraform version and setup
// requirements and configuration body
type Setup struct {
	// Version is the version of Terraform that this workspace would require as
	// minimum.
	Version string

	// Requirement contains the provider requirements of the workspace to work,
	// which is mostly the version and source of the provider.
	Requirement ProviderRequirement

	// Configuration contains the provider configuration parameters of the given
	// Terraform provider, such as access token.
	Configuration ProviderConfiguration

	// ClientMetadata contains arbitrary metadata that the provider would like
	// to pass but not available as part of Terraform's provider configuration.
	// For example, AWS account id is needed for certain ID calculations but is
	// not part of the Terraform AWS Provider configuration, so it could be
	// made available only by this map.
	ClientMetadata map[string]string

	// Scheduler specifies the provider scheduler to be used for the Terraform
	// workspace being setup. If not set, no scheduler is configured and
	// the lifecycle of Terraform provider processes will be managed by
	// the Terraform CLI.
	Scheduler ProviderScheduler

	Meta any

	FrameworkProvider fwprovider.Provider
}

// Map returns the Setup object in map form. The initial reason was so that
// we don't import the terraform package in places where GetIDFn is overridden
// because it can cause circular dependency.
func (s Setup) Map() map[string]any {
	return map[string]any{
		"version": s.Version,
		"requirement": map[string]string{
			"source":  s.Requirement.Source,
			"version": s.Requirement.Version,
		},
		"configuration":   s.Configuration,
		"client_metadata": s.ClientMetadata,
	}
}

// WorkspaceStoreOption lets you configure the workspace store.
type WorkspaceStoreOption func(*WorkspaceStore)

// WithFs lets you set the fs of WorkspaceStore. Used mostly for testing.
func WithFs(fs afero.Fs) WorkspaceStoreOption {
	return func(ws *WorkspaceStore) {
		ws.fs = afero.Afero{Fs: fs}
	}
}

// WithProcessReportInterval enables the upjet.terraform.running_processes
// metric, which periodically reports the total number of Terraform CLI and
// Terraform provider processes in the system.
func WithProcessReportInterval(d time.Duration) WorkspaceStoreOption {
	return func(ws *WorkspaceStore) {
		ws.processReportInterval = d
	}
}

// WithDisableInit disables `terraform init` invocations in case
// workspace initialization is not needed (e.g., when using the
// shared gRPC server runtime).
func WithDisableInit(disable bool) WorkspaceStoreOption {
	return func(ws *WorkspaceStore) {
		ws.disableInit = disable
	}
}

// WithFeatures sets the features of the workspace store.
func WithFeatures(f *feature.Flags) WorkspaceStoreOption {
	return func(ws *WorkspaceStore) {
		ws.features = f
	}
}

// NewWorkspaceStore returns a new WorkspaceStore.
func NewWorkspaceStore(l logging.Logger, opts ...WorkspaceStoreOption) *WorkspaceStore {
	ws := &WorkspaceStore{
		store:    map[types.UID]*Workspace{},
		logger:   l,
		mu:       sync.Mutex{},
		fs:       afero.Afero{Fs: afero.NewOsFs()},
		executor: exec.New(),
		features: &feature.Flags{},
	}
	for _, f := range opts {
		f(ws)
	}
	ws.initMetrics()
	if ws.processReportInterval != 0 {
		go ws.reportTFProcesses(ws.processReportInterval)
	}
	return ws
}

// WorkspaceStore allows you to manage multiple Terraform workspaces.
type WorkspaceStore struct {
	// store holds information about ongoing operations of given resource.
	// Since there can be multiple calls that add/remove values from the map at
	// the same time, it has to be safe for concurrency since those operations
	// cause rehashing in some cases.
	store                 map[types.UID]*Workspace
	logger                logging.Logger
	mu                    sync.Mutex
	processReportInterval time.Duration
	fs                    afero.Afero
	executor              exec.Interface
	disableInit           bool
	features              *feature.Flags
}

// Workspace makes sure the Terraform workspace for the given resource is ready
// to be used and returns the Workspace object configured to work in that
// workspace folder in the filesystem.
func (ws *WorkspaceStore) Workspace(ctx context.Context, c resource.SecretClient, tr resource.Terraformed, ts Setup, cfg *config.Resource) (*Workspace, error) { //nolint:gocyclo
	dir := filepath.Join(ws.fs.GetTempDir(""), string(tr.GetUID()))
	if err := ws.fs.MkdirAll(dir, os.ModePerm); err != nil {
		return nil, errors.Wrap(err, "cannot create directory for workspace")
	}
	ws.mu.Lock()
	w, ok := ws.store[tr.GetUID()]
	if !ok {
		l := ws.logger.WithValues("workspace", dir)
		ws.store[tr.GetUID()] = NewWorkspace(dir, WithLogger(l), WithExecutor(ws.executor), WithFilterFn(ts.filterSensitiveInformation))
		w = ws.store[tr.GetUID()]
	}
	ws.mu.Unlock()
	// If there is an ongoing operation, no changes should be made in the
	// workspace files.
	if w.LastOperation.IsRunning() {
		return w, nil
	}

	// these are guaranteed to be never nil, defensively check just in case
	if cfg.TerraformResource == nil || cfg.TerraformResource.Schema == nil {
		return nil, errors.New("no Terraform schema found for resource")
	}
	_, hasIDInSchema := cfg.TerraformResource.Schema["id"]
	fp, err := NewFileProducer(ctx, c, dir, tr, ts, cfg, WithFileProducerFeatures(ws.features), WithHasIDAttribute(hasIDInSchema))
	if err != nil {
		return nil, errors.Wrap(err, "cannot create a new file producer")
	}

	// NOTE(erhan): some TF plugin framework-style resources do not have the
	// `id` attribute in their schema. We anyway set it here, in case we use it
	// as import ID. In TF CRUD operations, we ignore this for id-less resources.
	externalName := meta.GetExternalName(fp.Resource)
	tfStateID, err := fp.Config.ExternalName.GetIDFn(ctx, externalName, fp.parameters, fp.Setup.Map())
	if err != nil {
		return nil, errors.Wrap(err, errGetID)
	}

	// Use GetImportIDFn for the import ID when configured, otherwise
	// fall back to GetIDFn. This allows providers where the TF import
	// format differs from the state d.Id() format (e.g. plain text vs
	// base64-encoded compound keys).
	w.terraformID = tfStateID
	if fp.Config.ExternalName.GetImportIDFn != nil {
		w.terraformID, err = fp.Config.ExternalName.GetImportIDFn(ctx, externalName, fp.parameters, fp.Setup.Map())
		if err != nil {
			return nil, errors.Wrap(err, errGetID)
		}
	}

	if err := fp.EnsureTFState(ctx, tfStateID); err != nil {
		return nil, errors.Wrap(err, "cannot ensure tfstate file")
	}

	isNeedProviderUpgrade := false
	if !ws.disableInit {
		isNeedProviderUpgrade, err = fp.needProviderUpgrade()
		if err != nil {
			return nil, errors.Wrap(err, "cannot check if a Terraform dependency update is required")
		}
	}

	if w.ProviderHandle, err = fp.WriteMainTF(); err != nil {
		return nil, errors.Wrap(err, "cannot write main tf file")
	}
	if isNeedProviderUpgrade {
		out, err := w.runTF(ctx, ModeSync, "init", "-upgrade", "-input=false")
		w.logger.Debug("init -upgrade ended", "out", ts.filterSensitiveInformation(string(out)))
		if err != nil {
			return w, errors.Wrapf(err, "cannot upgrade workspace: %s", ts.filterSensitiveInformation(string(out)))
		}
	}
	if ws.disableInit {
		return w, nil
	}
	_, err = ws.fs.Stat(filepath.Join(dir, ".terraform.lock.hcl"))
	if xpresource.Ignore(os.IsNotExist, err) != nil {
		return nil, errors.Wrap(err, "cannot stat init lock file")
	}
	// We need to initialize only if the workspace hasn't been initialized yet.
	if !os.IsNotExist(err) {
		return w, nil
	}
	out, err := w.runTF(ctx, ModeSync, "init", "-input=false")
	w.logger.Debug("init ended", "out", ts.filterSensitiveInformation(string(out)))
	return w, errors.Wrapf(err, "cannot init workspace: %s", ts.filterSensitiveInformation(string(out)))
}

// Remove deletes the workspace directory from the filesystem and erases its
// record from the store.
func (ws *WorkspaceStore) Remove(obj xpresource.Object) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	w, ok := ws.store[obj.GetUID()]
	if !ok {
		return nil
	}
	if err := ws.fs.RemoveAll(w.dir); err != nil {
		return errors.Wrap(err, "cannot remove workspace folder")
	}
	delete(ws.store, obj.GetUID())
	return nil
}

func (ws *WorkspaceStore) initMetrics() {
	for _, mode := range []ExecMode{ModeSync, ModeASync} {
		for _, subcommand := range []string{"init", "apply", "destroy", "plan"} {
			metrics.CLIExecutions.WithLabelValues(subcommand, mode.String()).Set(0)
		}
	}
}

// filterSensitiveInformation replaces each run of s covered by a provider
// configuration value with a single REDACTED marker. Matches are found in the
// original string, so a value that overlaps another one, or that is a
// substring of the marker, cannot leave part of a secret behind.
func (ts Setup) filterSensitiveInformation(s string) string {
	values := sensitiveValues(ts.Configuration)
	if len(values) == 0 {
		return s
	}
	redact := make([]bool, len(s))
	for _, v := range values {
		for i := 0; ; {
			j := strings.Index(s[i:], v)
			if j < 0 {
				break
			}
			for k := i + j; k < i+j+len(v); k++ {
				redact[k] = true
			}
			i += j + 1
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		switch {
		case !redact[i]:
			b.WriteByte(s[i])
		case i == 0 || !redact[i-1]:
			b.WriteString("REDACTED")
		}
	}
	return b.String()
}

// sensitiveValues returns the distinct non-empty string values of the
// provider configuration, including the ones nested in blocks, lists, maps and
// struct fields, such as credentials under a list of objects or a map of
// headers. It collects each value as the configuration holds it and as
// main.tf.json holds it, where []byte values are base64 encoded and values
// with their own JSON encoding use it. The configuration must not contain a
// cycle: WriteMainTF encodes it with json.JSParser before any command whose
// output is filtered, and that encoding cannot handle one either.
func sensitiveValues(pc ProviderConfiguration) []string {
	values := appendStrings(nil, reflect.ValueOf(pc))
	// The same encoding as WriteMainTF. If it fails, there is no main.tf.json
	// to quote, and the values above are all the output can contain.
	if raw, err := json.JSParser.Marshal(pc); err == nil {
		dec := json.JSParser.NewDecoder(bytes.NewReader(raw))
		// Numbers stay json.Number, so one that does not fit a float64 cannot
		// fail the decoding, and appendJSONStrings skips them.
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err == nil {
			values = appendJSONStrings(values, doc)
		}
	}
	slices.Sort(values)
	return slices.Compact(values)
}

// appendStrings appends the non-empty strings found in v, walking into
// interfaces, pointers, map values, slices, arrays and struct fields.
func appendStrings(values []string, v reflect.Value) []string {
	switch v.Kind() { //nolint:exhaustive // other kinds hold no strings
	case reflect.String:
		if s := v.String(); s != "" {
			values = append(values, s)
		}
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			values = appendStrings(values, v.Elem())
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			values = appendStrings(values, iter.Value())
		}
	case reflect.Slice, reflect.Array:
		values = appendElements(values, v)
	case reflect.Struct:
		values = appendFields(values, v)
	}
	return values
}

// appendElements appends the strings found in the elements of the slice or
// array v. A slice or array of bytes, of any byte type, counts as one string.
func appendElements(values []string, v reflect.Value) []string {
	if v.Type().Elem().Kind() == reflect.Uint8 {
		b := make([]byte, v.Len())
		for i := range b {
			b[i] = byte(v.Index(i).Uint()) //nolint:gosec // the element kind is Uint8, so the value fits a byte
		}
		if len(b) > 0 {
			values = append(values, string(b))
		}
		return values
	}
	for i := range v.Len() {
		values = appendStrings(values, v.Index(i))
	}
	return values
}

// appendFields appends the strings found in the fields of the struct v that
// main.tf.json holds: exported fields not tagged json:"-", and the fields of
// embedded structs, which JSON promotes even when the embedded type is
// unexported.
func appendFields(values []string, v reflect.Value) []string {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Tag.Get("json") == "-" {
			continue
		}
		embeddedStruct := f.Anonymous && (f.Type.Kind() == reflect.Struct ||
			f.Type.Kind() == reflect.Pointer && f.Type.Elem().Kind() == reflect.Struct)
		if !f.IsExported() && !embeddedStruct {
			continue
		}
		values = appendStrings(values, v.Field(i))
	}
	return values
}

// appendJSONStrings appends the non-empty strings of a document decoded with
// UseNumber, leaving out its numbers.
func appendJSONStrings(values []string, doc any) []string {
	switch d := doc.(type) {
	case string:
		if d != "" {
			values = append(values, d)
		}
	case map[string]any:
		for _, e := range d {
			values = appendJSONStrings(values, e)
		}
	case []any:
		for _, e := range d {
			values = appendJSONStrings(values, e)
		}
	}
	return values
}

func (ws *WorkspaceStore) reportTFProcesses(interval time.Duration) {
	for _, t := range []string{"cli", "provider"} {
		metrics.TFProcesses.WithLabelValues(t).Set(0)
	}
	t := time.NewTicker(interval)
	for range t.C {
		processes, err := ps.Processes()
		if err != nil {
			ws.logger.Debug("Failed to list processes", "err", err)
			continue
		}
		cliCount, providerCount := 0.0, 0.0
		for _, p := range processes {
			e := p.Executable()
			switch {
			case e == "terraform":
				cliCount++
			case strings.HasPrefix(e, "terraform-"):
				providerCount++
			}
		}
		metrics.TFProcesses.WithLabelValues("cli").Set(cliCount)
		metrics.TFProcesses.WithLabelValues("provider").Set(providerCount)
	}
}
