// Copyright 2026, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package offline runs a preview with no state, no backend and no cloud credentials: providers are mocks, invokes
// and stack references come from a fixtures file, and secrets are placeholders.
package offline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/blang/semver"
	"gopkg.in/yaml.v3"

	"github.com/pulumi/pulumi/pkg/v3/resource/deploy/deploytest"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/env"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
)

// FixturesFile is the default name of the fixtures file, next to Pulumi.yaml.
const FixturesFile = "PulumiOffline.yaml"

// Fixtures holds what only a deployment could give: config for the run, data source results and other stacks'
// outputs.
type Fixtures struct {
	// Stack names the stack to preview as, unless --stack is given.
	Stack string `yaml:"stack"`
	// Config is applied after the stack's config file and before --config.
	Config map[string]any `yaml:"config"`
	// Invokes are data source results, by full token (aws:ec2/getAmi:getAmi) or function name (getAmi).
	Invokes map[string]any `yaml:"invokes"`
	// StackReferences are other stacks' outputs, by stack name (in full, or its trailing segments).
	StackReferences map[string]any `yaml:"stackReferences"`
	// Values are what the program's own side effects would give, for pulumi.runtime.offlineValue(name, ...).
	Values map[string]any `yaml:"values"`
	// Mocks names a module with the program's unit-test mocks (as for pulumi.runtime.setMocks); its `call` answers
	// invokes before the fixtures do.
	Mocks string `yaml:"mocks"`
	// AllowNetwork lets the program make network calls and start processes.
	AllowNetwork bool `yaml:"allowNetwork"`
	// Providers is "mock" (the default: inputs pass through) or "check": the real provider's Check fills in
	// defaults and generated names when its plugin is installed. Nothing else of the real provider runs.
	Providers string `yaml:"providers"`
}

// ReadFixtures reads a fixtures file. A missing file is no fixtures.
func ReadFixtures(path string) (*Fixtures, error) {
	f := &Fixtures{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(b, f); err != nil {
		return nil, fmt.Errorf("reading fixtures %s: %w", path, err)
	}
	return f, nil
}

// Report collects what the run had to make up, so the user can tell which results rest on fixtures or unknowns.
type Report struct {
	mu                 sync.Mutex
	InvokesWithFixture map[string]int
	InvokesUnknown     map[string]int
	StackRefsFixture   map[string]int
	StackRefsUnknown   map[string]int
	Components         map[string]int
	Blocked            map[string]int
	CheckUsed          map[string]int
	CheckUnavailable   map[string]int
}

func NewReport() *Report {
	return &Report{
		InvokesWithFixture: map[string]int{},
		InvokesUnknown:     map[string]int{},
		StackRefsFixture:   map[string]int{},
		StackRefsUnknown:   map[string]int{},
		Components:         map[string]int{},
		Blocked:            map[string]int{},
		CheckUsed:          map[string]int{},
		CheckUnavailable:   map[string]int{},
	}
}

func (r *Report) add(m map[string]int, k string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m[k]++
}

// Lines renders the report for the end of the preview.
func (r *Report) Lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []string
	section := func(title string, m map[string]int) {
		if len(m) == 0 {
			return
		}
		lines = append(lines, title+": "+strings.Join(sortedKeys(m), ", "))
	}
	section("Invokes answered from fixtures", r.InvokesWithFixture)
	section("Invokes with no fixture (results unknown)", r.InvokesUnknown)
	section("Stack references answered from fixtures", r.StackRefsFixture)
	section("Stack references with no fixture (outputs unknown)", r.StackRefsUnknown)
	section("Components from plugins (shown without their children)", r.Components)
	section("Providers whose real Check ran", r.CheckUsed)
	section("Providers whose real Check couldn't run (mocked)", r.CheckUnavailable)
	if len(r.Blocked) > 0 {
		keys := sortedKeys(r.Blocked)
		lines = append(lines, "Blocked program side effects:")
		for _, k := range keys {
			lines = append(lines, "  "+k)
		}
	}
	return lines
}

// AddBlocked records a side effect the program's SDK blocked, from its "offline: blocked ..." warning.
func (r *Report) AddBlocked(what string) { r.add(r.Blocked, what) }

// Summary is the report as data, for --json.
func (r *Report) Summary() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string][]string{
		"invokesFromFixtures":         sortedKeys(r.InvokesWithFixture),
		"invokesUnknown":              sortedKeys(r.InvokesUnknown),
		"stackReferencesFromFixtures": sortedKeys(r.StackRefsFixture),
		"stackReferencesUnknown":      sortedKeys(r.StackRefsUnknown),
		"componentsWithoutChildren":   sortedKeys(r.Components),
		"blocked":                     sortedKeys(r.Blocked),
		"providerCheck":               sortedKeys(r.CheckUsed),
		"providerCheckUnavailable":    sortedKeys(r.CheckUnavailable),
	}
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Host wraps a real plugin host (for language runtimes and policy packs) and replaces every provider with a mock.
type Host struct {
	plugin.Host
	fixtures *Fixtures
	report   *Report
}

func NewHost(inner plugin.Host, fixtures *Fixtures, report *Report) *Host {
	return &Host{Host: inner, fixtures: fixtures, report: report}
}

func (h *Host) Provider(
	ctx *plugin.Context, descriptor workspace.PluginDescriptor, e env.Env,
) (plugin.Provider, error) {
	mock := h.newProvider(descriptor.Name, descriptor.Version)
	if h.fixtures.Providers != "check" || h.Host == nil {
		return mock, nil
	}
	real, err := h.Host.Provider(ctx, descriptor, e)
	if err != nil || real == nil {
		h.report.add(h.report.CheckUnavailable, descriptor.Name)
		return mock, nil
	}
	return &checkingProvider{Provider: mock, real: real, name: descriptor.Name, report: h.report}, nil
}

// checkingProvider is a mock provider whose Check is the real provider's: defaults, generated names and validation
// come from the provider, and nothing that would reach the cloud runs (no Configure, Create, Read or Invoke). If the
// real Check fails, the mock's is used and the provider is reported.
type checkingProvider struct {
	*deploytest.Provider
	real   plugin.Provider
	name   string
	report *Report
	failed bool
	config property.Map
}

// checkTimeout bounds each call to the real provider: a provider that waits on the cloud falls back to the mock.
const checkTimeout = 10 * time.Second

// offlineProviderConfig is what lets a provider configure without credentials or network. Only AWS is known here
// (a POC); other providers are configured as they are.
func offlineProviderConfig(name string, inputs property.Map) property.Map {
	if name != "aws" {
		return inputs
	}
	m := inputs.AsMap()
	for k, v := range map[string]property.Value{
		"skipCredentialsValidation": property.New("true"),
		"skipRequestingAccountId":   property.New("true"),
		"skipMetadataApiCheck":      property.New("true"),
		"skipRegionValidation":      property.New("true"),
		"accessKey":                 property.New("offline"),
		"secretKey":                 property.New("offline"),
		"region":                    property.New("us-east-1"),
	} {
		if _, has := m[k]; !has {
			m[k] = v
		}
	}
	return property.NewMap(m)
}

func (p *checkingProvider) fail() {
	if !p.failed {
		p.failed = true
		p.report.add(p.report.CheckUnavailable, p.name)
	}
}

func (p *checkingProvider) CheckConfig(
	ctx context.Context, req plugin.CheckConfigRequest,
) (plugin.CheckConfigResponse, error) {
	real := req
	real.News = offlineProviderConfig(p.name, req.News)
	tctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	resp, err := p.real.CheckConfig(tctx, real)
	if err != nil || len(resp.Failures) > 0 {
		p.fail()
		return p.Provider.CheckConfig(ctx, req)
	}
	p.config = resp.Properties
	return p.Provider.CheckConfig(ctx, req)
}

func (p *checkingProvider) Configure(
	ctx context.Context, req plugin.ConfigureRequest,
) (plugin.ConfigureResponse, error) {
	if !p.failed {
		real := req
		real.Inputs = offlineProviderConfig(p.name, req.Inputs)
		if p.config.Len() > 0 {
			real.Inputs = offlineProviderConfig(p.name, p.config)
		}
		tctx, cancel := context.WithTimeout(ctx, checkTimeout)
		_, err := p.real.Configure(tctx, real)
		cancel()
		if err != nil {
			p.fail()
		}
	}
	return p.Provider.Configure(ctx, req)
}

func (p *checkingProvider) Check(ctx context.Context, req plugin.CheckRequest) (plugin.CheckResponse, error) {
	if !p.failed {
		// The provider gets real unknowns where the engine named outputs, so it doesn't validate the names; they're
		// put back in its result.
		real := req
		real.NewInputs = withRefsUnknown(req.NewInputs)
		tctx, cancel := context.WithTimeout(ctx, checkTimeout)
		resp, err := p.real.Check(tctx, real)
		cancel()
		if err == nil {
			p.report.add(p.report.CheckUsed, p.name)
			resp.Properties = restoreRefs(property.New(req.NewInputs), property.New(resp.Properties)).AsMap()
			return resp, nil
		}
		p.fail()
	}
	return p.Provider.Check(ctx, req)
}

func (p *checkingProvider) GetSchema(
	ctx context.Context, req plugin.GetSchemaRequest,
) (plugin.GetSchemaResponse, error) {
	return p.real.GetSchema(ctx, req)
}

func (p *checkingProvider) Close() error {
	return p.real.Close()
}

func (h *Host) ProviderFromPath(ctx *plugin.Context, path string, e env.Env) (plugin.Provider, error) {
	return h.newProvider(path, nil), nil
}

// ResolvePlugin reports every provider as present: the mocks need no binary.
func (h *Host) ResolvePlugin(ctx *plugin.Context, spec workspace.PluginDescriptor) (*workspace.PluginInfo, error) {
	if spec.Kind == "resource" {
		info := &workspace.PluginInfo{Name: spec.Name, Kind: spec.Kind, Version: spec.Version}
		return info, nil
	}
	return h.Host.ResolvePlugin(ctx, spec)
}

func (h *Host) newProvider(name string, version *semver.Version) *deploytest.Provider {
	v := semver.Version{Major: 1}
	if version != nil {
		v = *version
	}
	return &deploytest.Provider{
		Name:    name,
		Package: tokens.Package(name),
		Version: v,
		// Parameterized packages (registerPackage) are accepted as they are.
		ParameterizeF: func(
			_ context.Context, req plugin.ParameterizeRequest,
		) (plugin.ParameterizeResponse, error) {
			switch p := req.Parameters.(type) {
			case *plugin.ParameterizeValue:
				return plugin.ParameterizeResponse{Name: p.Name, Version: p.Version}, nil
			default:
				return plugin.ParameterizeResponse{}, errors.New("offline: parameterization by arguments is not supported")
			}
		},
		// Known inputs come back as outputs; everything else a provider would fill in stays unknown.
		CreateF: func(_ context.Context, req plugin.CreateRequest) (plugin.CreateResponse, error) {
			return plugin.CreateResponse{Properties: req.Properties}, nil
		},
		// Components implemented in a plugin (awsx, eks) are registered as they are, with no children: their
		// implementation doesn't run offline.
		ConstructF: func(
			_ context.Context, req plugin.ConstructRequest, monitor *deploytest.ResourceMonitor,
		) (plugin.ConstructResponse, error) {
			resp, err := monitor.RegisterResource(req.Type, req.Name, false, deploytest.ResourceOptions{
				Parent: req.Parent,
				Inputs: req.Inputs,
			})
			if err != nil {
				return plugin.ConstructResponse{}, err
			}
			h.report.add(h.report.Components, string(req.Type))
			return plugin.ConstructResponse{URN: resp.URN, Outputs: property.Map{}}, nil
		},
		InvokeF: func(_ context.Context, req plugin.InvokeRequest) (plugin.InvokeResponse, error) {
			return h.invoke(req.Tok), nil
		},
	}
}

func (h *Host) invoke(tok tokens.ModuleMember) plugin.InvokeResponse {
	full := string(tok)
	short := full
	if i := strings.LastIndex(full, ":"); i >= 0 {
		short = full[i+1:]
	}
	for _, key := range []string{full, short} {
		if v, ok := h.fixtures.Invokes[key]; ok {
			if m, ok := v.(map[string]any); ok {
				h.report.add(h.report.InvokesWithFixture, full)
				return plugin.InvokeResponse{Properties: toPropertyMap(m)}
			}
		}
	}
	h.report.add(h.report.InvokesUnknown, full)
	return plugin.InvokeResponse{Properties: property.Map{}}
}

// BackendClient answers stack references from fixtures.
type BackendClient struct {
	fixtures *Fixtures
	report   *Report
}

func NewBackendClient(fixtures *Fixtures, report *Report) *BackendClient {
	return &BackendClient{fixtures: fixtures, report: report}
}

func (c *BackendClient) GetStackOutputs(
	ctx context.Context, name string, onDecryptError func(error) error,
) (property.Map, error) {
	for key, v := range c.fixtures.StackReferences {
		if key == name || strings.HasSuffix(name, "/"+key) {
			if m, ok := v.(map[string]any); ok {
				c.report.add(c.report.StackRefsFixture, name)
				return toPropertyMap(m), nil
			}
		}
	}
	c.report.add(c.report.StackRefsUnknown, name)
	return property.Map{}, nil
}

func (c *BackendClient) GetStackResourceOutputs(ctx context.Context, stackName string) (property.Map, error) {
	return property.Map{}, nil
}

func toPropertyMap(m map[string]any) property.Map {
	return resource.FromResourcePropertyMap(resource.NewPropertyMapFromMap(m))
}

var refPattern = regexp.MustCompile(`output-[0-9a-f]{16}\.`)

// withRefsUnknown replaces every string that names an unknown output (an identifiable unknown, or text built from
// one) with a plain unknown.
func withRefsUnknown(m property.Map) property.Map {
	return unknownRefs(property.New(m)).AsMap()
}

func unknownRefs(v property.Value) property.Value {
	switch {
	case v.IsString() && refPattern.MatchString(v.AsString()):
		return property.New(property.Computed).WithSecret(v.IsSecret())
	case v.IsMap():
		out := map[string]property.Value{}
		for k, e := range v.AsMap().All() {
			out[k] = unknownRefs(e)
		}
		return property.New(out).WithSecret(v.IsSecret())
	case v.IsArray():
		out := make([]property.Value, 0, v.AsArray().Len())
		for _, e := range v.AsArray().All() {
			out = append(out, unknownRefs(e))
		}
		return property.New(out).WithSecret(v.IsSecret())
	}
	return v
}

// restoreRefs puts the original output names back where the provider's result has the unknowns they became.
func restoreRefs(orig, got property.Value) property.Value {
	switch {
	case orig.IsString() && refPattern.MatchString(orig.AsString()):
		return orig
	case orig.IsMap() && got.IsMap():
		out := got.AsMap().AsMap()
		for k, e := range orig.AsMap().All() {
			if g, ok := out[k]; ok {
				out[k] = restoreRefs(e, g)
			} else if e.IsString() && refPattern.MatchString(e.AsString()) {
				out[k] = e
			}
		}
		return property.New(out).WithSecret(got.IsSecret())
	case orig.IsArray() && got.IsArray() && orig.AsArray().Len() == got.AsArray().Len():
		out := make([]property.Value, 0, got.AsArray().Len())
		for i, g := range got.AsArray().All() {
			out = append(out, restoreRefs(orig.AsArray().Get(i), g))
		}
		return property.New(out).WithSecret(got.IsSecret())
	}
	return got
}
