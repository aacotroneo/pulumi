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

package offline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
)

func TestFixtures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, FixturesFile)
	require.NoError(t, os.WriteFile(path, []byte(`
stack: prod
invokes:
  getAvailabilityZones:
    names: [us-west-2a]
  aws:index/getCallerIdentity:getCallerIdentity:
    accountId: "123456789012"
stackReferences:
  network/prod:
    vpcId: vpc-1
`), 0o600))

	f, err := ReadFixtures(path)
	require.NoError(t, err)
	assert.Equal(t, "prod", f.Stack)

	report := NewReport()
	h := NewHost(nil, f, report)

	// By function name, by full token, and missing.
	r := h.invoke("aws:index/getAvailabilityZones:getAvailabilityZones")
	assert.Equal(t, "us-west-2a", r.Properties.Get("names").AsArray().Get(0).AsString())
	r = h.invoke("aws:index/getCallerIdentity:getCallerIdentity")
	assert.Equal(t, "123456789012", r.Properties.Get("accountId").AsString())
	r = h.invoke("aws:ec2/getVpc:getVpc")
	assert.Equal(t, 0, r.Properties.Len())

	// Stack references match on the full name or its trailing segments.
	c := NewBackendClient(f, report)
	outs, err := c.GetStackOutputs(t.Context(), "acme/network/prod", nil)
	require.NoError(t, err)
	assert.Equal(t, "vpc-1", outs.Get("vpcId").AsString())
	outs, err = c.GetStackOutputs(t.Context(), "acme/other/prod", nil)
	require.NoError(t, err)
	assert.Equal(t, 0, outs.Len())

	assert.Equal(t, []string{
		"Invokes answered from fixtures: aws:index/getAvailabilityZones:getAvailabilityZones, " +
			"aws:index/getCallerIdentity:getCallerIdentity",
		"Invokes with no fixture (results unknown): aws:ec2/getVpc:getVpc",
		"Stack references answered from fixtures: acme/network/prod",
		"Stack references with no fixture (outputs unknown): acme/other/prod",
	}, report.Lines())

	// Every provider is a mock that echoes its inputs.
	p, err := h.Provider(nil, workspace.PluginDescriptor{Name: "aws"}, nil)
	require.NoError(t, err)
	resp, err := p.Create(t.Context(), plugin.CreateRequest{Properties: r.Properties, Preview: true})
	require.NoError(t, err)
	assert.Equal(t, r.Properties, resp.Properties)
}

func TestMissingFixtures(t *testing.T) {
	t.Parallel()

	f, err := ReadFixtures(filepath.Join(t.TempDir(), FixturesFile))
	require.NoError(t, err)
	assert.Empty(t, f.Invokes)
}
