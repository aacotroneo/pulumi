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
	"sort"
	"strings"
	"sync"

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
}

func NewReport() *Report {
	return &Report{
		InvokesWithFixture: map[string]int{},
		InvokesUnknown:     map[string]int{},
		StackRefsFixture:   map[string]int{},
		StackRefsUnknown:   map[string]int{},
		Components:         map[string]int{},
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
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		lines = append(lines, title+": "+strings.Join(keys, ", "))
	}
	section("Invokes answered from fixtures", r.InvokesWithFixture)
	section("Invokes with no fixture (results unknown)", r.InvokesUnknown)
	section("Stack references answered from fixtures", r.StackRefsFixture)
	section("Stack references with no fixture (outputs unknown)", r.StackRefsUnknown)
	section("Components from plugins (shown without their children)", r.Components)
	return lines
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
	return h.newProvider(descriptor.Name, descriptor.Version), nil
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

func (h *Host) newProvider(name string, version *semver.Version) plugin.Provider {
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
