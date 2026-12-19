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

	pkgresource "github.com/pulumi/pulumi/pkg/v3/resource"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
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

func TestCheckHidesOutputNames(t *testing.T) {
	t.Parallel()

	ref := "output-0123456789abcdef.arn"
	in := property.NewMap(map[string]property.Value{
		"role":   property.New(ref),
		"name":   property.New("logs"),
		"policy": property.New(`{"Resource":"` + ref + `"}`),
		"tags":   property.New(map[string]property.Value{"team": property.New("search")}),
	})
	hidden := withRefsUnknown(in)
	assert.True(t, hidden.Get("role").IsComputed())
	assert.True(t, hidden.Get("policy").IsComputed())
	assert.Equal(t, "logs", hidden.Get("name").AsString())

	// The provider fills in a default and leaves the unknowns; the names come back.
	got := hidden.AsMap()
	got["region"] = property.New("us-west-2")
	restored := restoreRefs(property.New(in), property.New(got)).AsMap()
	assert.Equal(t, ref, restored.Get("role").AsString())
	assert.Equal(t, "us-west-2", restored.Get("region").AsString())
	assert.Equal(t, "search", restored.Get("tags").AsMap().Get("team").AsString())
}

func TestContextBuilder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"),
		[]byte(`{"name":"app","dependencies":{"@pulumi/aws":"^7.0.0","lib":"file:./lib"}}`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "lib"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib", "package.json"), []byte(`{"version":"2.0.0"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Pulumi.dev.yaml"),
		[]byte("config:\n  app:region: us-west-2\n  app:password:\n    secure: abc\n"), 0o600))
	sdkFile := filepath.Join(dir, "sdk.json")
	require.NoError(t, os.WriteFile(sdkFile, []byte(`{"createdInApply":["aws:s3/bucket:Bucket::b"],`+
		`"configRead":[{"key":"app:region","file":"index.ts","line":3}]}`), 0o600))

	b := &ContextBuilder{
		Project: &workspace.Project{Name: "app", Runtime: workspace.NewProjectRuntimeInfo("nodejs", nil)},
		Root:    dir, Stack: "dev", StackConfigPath: filepath.Join(dir, "Pulumi.dev.yaml"), SDKFile: sdkFile,
	}
	urn := resource.URN("urn:pulumi:dev::app::aws:s3/bucket:Bucket::b")
	ctx := b.Build([]*pkgresource.State{{
		URN: urn, Type: "aws:s3/bucket:Bucket", Custom: true, Protect: true,
		Provider:       "urn:pulumi:dev::app::pulumi:providers:aws::default::04da6b54",
		SourcePosition: "project:///src/app.ts#12,5",
		Inputs: resource.PropertyMap{
			"password": resource.MakeSecret(resource.NewProperty("x")),
		},
	}})

	r := ctx["resources"].(map[string]any)[string(urn)].(map[string]any)
	assert.Equal(t, "src/app.ts", r["file"])
	assert.Equal(t, float64(12), r["line"])
	assert.Equal(t, true, r["createdInApply"])
	assert.Equal(t, []any{"password"}, r["secretInputs"])
	assert.Equal(t, "urn:pulumi:dev::app::pulumi:providers:aws::default", r["provider"])
	assert.Equal(t, map[string]any{"protect": true}, r["options"])

	program := ctx["program"].(map[string]any)
	assert.Equal(t, "package-lock.json", program["lockfile"])
	assert.Equal(t, map[string]any{"dir": "lib", "version": "2.0.0"}, program["localPackages"].(map[string]any)["lib"])
	require.Len(t, program["configRead"], 1)

	stackConfig := ctx["project"].(map[string]any)["stackConfig"].(map[string]any)
	assert.Equal(t, map[string]any{"secure": false, "value": "us-west-2"}, stackConfig["app:region"])
	assert.Equal(t, map[string]any{"secure": true}, stackConfig["app:password"])
}
