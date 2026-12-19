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

// The program context: what an offline preview knows about the program beyond each resource's inputs, for policies
// about code, components and conventions rather than cloud settings. The analyzer protocol has no field for it, so
// it rides on the root Stack resource's props, under "scan", in what stack policies see. Resource policies never see
// the Stack, so existing packs' results don't change.
//
// It has three sources: the engine (where each resource was declared, its options and provider, its secret inputs),
// the program's SDK (config reads, imports, nondeterministic calls, blocked side effects, resources created inside
// `apply`, invokes, stack outputs), and the project's files (Pulumi.yaml, the stack's config file, package.json).

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	pkgresource "github.com/pulumi/pulumi/pkg/v3/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
)

// ContextBuilder builds the program context once the program has run.
type ContextBuilder struct {
	Project         *workspace.Project
	Root            string // the project directory
	Stack           string
	StackConfigPath string
	// SDKFile is where the program's SDK writes what it recorded (PULUMI_OFFLINE_CONTEXT_FILE).
	SDKFile string
}

// sdkContext is what the Node.js SDK records in an offline preview.
type sdkContext struct {
	ConfigRead     []map[string]any `json:"configRead"`
	Imports        []map[string]any `json:"imports"`
	Nondeterminism []map[string]any `json:"nondeterminism"`
	SideEffects    []map[string]any `json:"sideEffects"`
	CreatedInApply []string         `json:"createdInApply"`
	Invokes        []string         `json:"invokes"`
	Outputs        []map[string]any `json:"outputs"`
	MissingConfig  []string         `json:"missingConfig"`
}

// Build assembles the context from the engine's view of the stack's resources. It goes through JSON so it's made of
// plain values only.
func (b *ContextBuilder) Build(states []*pkgresource.State) map[string]any {
	var sdk sdkContext
	if data, err := os.ReadFile(b.SDKFile); err == nil {
		_ = json.Unmarshal(data, &sdk)
	}
	inApply := map[string]bool{}
	for _, k := range sdk.CreatedInApply {
		inApply[k] = true
	}

	resources := map[string]any{}
	var stackRefs []string
	for _, s := range states {
		file, line, col := sourceLocation(s.SourcePosition)
		provider := s.Provider
		// A provider reference is "<urn>::<id>"; the id is unknown offline.
		if i := strings.LastIndex(provider, "::"); i > 0 && strings.HasPrefix(provider, "urn:") {
			provider = provider[:i]
		}
		entry := map[string]any{
			"file":           file,
			"line":           line,
			"column":         col,
			"custom":         s.Custom,
			"read":           s.External,
			"provider":       provider,
			"options":        resourceOptions(s),
			"secretInputs":   secretPaths(s.Inputs),
			"createdInApply": inApply[string(s.Type)+"::"+s.URN.Name()],
		}
		if s.External {
			entry["id"] = string(s.ID)
		}
		resources[string(s.URN)] = entry
		if s.Type == "pulumi:pulumi:StackReference" {
			stackRefs = append(stackRefs, s.URN.Name())
		}
	}
	sort.Strings(stackRefs)

	program := map[string]any{
		"configRead":      orEmpty(sdk.ConfigRead),
		"imports":         orEmpty(sdk.Imports),
		"nondeterminism":  orEmpty(sdk.Nondeterminism),
		"sideEffects":     orEmpty(sdk.SideEffects),
		"invokes":         orEmptyStrings(sdk.Invokes),
		"outputs":         orEmpty(sdk.Outputs),
		"missingConfig":   orEmptyStrings(sdk.MissingConfig),
		"stackReferences": orEmptyStrings(stackRefs),
	}
	maps.Copy(program, b.packageInfo())

	ctx := map[string]any{
		"version":   1,
		"stack":     b.Stack,
		"project":   b.projectInfo(),
		"codeRoot":  b.Root,
		"resources": resources,
		"program":   program,
	}
	data, err := json.Marshal(ctx)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

// sourceLocation splits a source position ("project:///src/app.ts#12,5") into its file, line and column.
func sourceLocation(pos string) (string, int, int) {
	pos, ok := strings.CutPrefix(pos, "project:///")
	if !ok || strings.Contains(pos, "node_modules") || strings.HasPrefix(pos, "..") {
		return "", 0, 0
	}
	file, frag, _ := strings.Cut(pos, "#")
	lineStr, colStr, _ := strings.Cut(frag, ",")
	line, _ := strconv.Atoi(lineStr)
	col, _ := strconv.Atoi(colStr)
	return file, line, col
}

func resourceOptions(s *pkgresource.State) map[string]any {
	o := map[string]any{}
	if s.Protect {
		o["protect"] = true
	}
	if s.RetainOnDelete {
		o["retainOnDelete"] = true
	}
	if len(s.IgnoreChanges) > 0 {
		o["ignoreChanges"] = s.IgnoreChanges
	}
	if len(s.ReplaceOnChanges) > 0 {
		o["replaceOnChanges"] = s.ReplaceOnChanges
	}
	if len(s.Aliases) > 0 {
		o["aliases"] = s.Aliases
	}
	if s.DeletedWith != "" {
		o["deletedWith"] = string(s.DeletedWith)
	}
	if len(s.AdditionalSecretOutputs) > 0 {
		o["additionalSecretOutputs"] = s.AdditionalSecretOutputs
	}
	if s.ImportID != "" {
		o["import"] = string(s.ImportID)
	}
	if ct := s.CustomTimeouts; ct.Create != 0 || ct.Update != 0 || ct.Delete != 0 {
		o["customTimeouts"] = map[string]any{"create": ct.Create, "update": ct.Update, "delete": ct.Delete}
	}
	return o
}

// secretPaths lists the input paths whose values the program marked secret, e.g. `password` or `tags.token`.
func secretPaths(props resource.PropertyMap) []string {
	out := []string{}
	var walk func(path string, v resource.PropertyValue)
	walk = func(path string, v resource.PropertyValue) {
		switch {
		case v.IsSecret():
			out = append(out, path)
		case v.IsOutput() && v.OutputValue().Secret:
			out = append(out, path)
		case v.IsObject():
			for k, e := range v.ObjectValue() {
				walk(path+"."+string(k), e)
			}
		case v.IsArray():
			for i, e := range v.ArrayValue() {
				walk(path+"["+strconv.Itoa(i)+"]", e)
			}
		}
	}
	for k, v := range props {
		walk(string(k), v)
	}
	for i := range out {
		out[i] = strings.TrimPrefix(out[i], ".")
	}
	sort.Strings(out)
	return out
}

// projectInfo is what the context says about the project and stack: Pulumi.yaml's config schema, and each key the
// stack's config file sets (with its value unless it's encrypted).
func (b *ContextBuilder) projectInfo() map[string]any {
	proj := b.Project
	fullKey := func(k string) string {
		if !strings.Contains(k, ":") {
			return string(proj.Name) + ":" + k
		}
		return k
	}
	config := map[string]any{}
	for k, v := range proj.Config {
		c := map[string]any{"description": v.Description, "secret": v.Secret}
		if v.Type != nil {
			c["type"] = *v.Type
		}
		if v.Default != nil {
			c["default"] = v.Default
		}
		if v.Value != nil {
			c["value"] = v.Value
		}
		config[fullKey(k)] = c
	}
	stackConfig := map[string]any{}
	if data, err := os.ReadFile(b.StackConfigPath); err == nil {
		var doc struct {
			Config map[string]any `yaml:"config"`
		}
		if yaml.Unmarshal(data, &doc) == nil {
			for k, v := range doc.Config {
				m, isMap := v.(map[string]any)
				_, secure := m["secure"]
				secure = isMap && secure
				entry := map[string]any{"secure": secure}
				if !secure {
					entry["value"] = v
				}
				stackConfig[fullKey(k)] = entry
			}
		}
	}
	info := map[string]any{
		"name":        string(proj.Name),
		"runtime":     proj.Runtime.Name(),
		"main":        proj.Main,
		"config":      config,
		"stackConfig": stackConfig,
		"description": "",
	}
	if proj.Description != nil {
		info["description"] = *proj.Description
	}
	return info
}

// packageInfo is the program's package.json, its lockfile, and the local packages it depends on (file: and
// workspace: dependencies).
func (b *ContextBuilder) packageInfo() map[string]any {
	type pkgJSON struct {
		Name            string            `json:"name"`
		Version         string            `json:"version"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	read := func(dir string) (pkgJSON, bool) {
		var p pkgJSON
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil || json.Unmarshal(data, &p) != nil {
			return p, false
		}
		return p, true
	}
	pkg, _ := read(b.Root)
	local := map[string]any{}
	for name, spec := range pkg.Dependencies {
		dir := ""
		if rest, ok := strings.CutPrefix(spec, "file:"); ok {
			dir = filepath.Join(b.Root, rest)
		} else if strings.HasPrefix(spec, "workspace:") {
			if real, err := filepath.EvalSymlinks(filepath.Join(b.Root, "node_modules", name)); err == nil {
				dir = real
			}
		}
		if dir == "" {
			continue
		}
		lp, _ := read(dir)
		rel, err := filepath.Rel(b.Root, dir)
		if err != nil {
			rel = dir
		}
		local[name] = map[string]any{"dir": rel, "version": lp.Version}
	}
	lockfile := ""
	for dir := b.Root; ; dir = filepath.Dir(dir) {
		for _, f := range []string{"package-lock.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb", "bun.lock"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
				if rel, err := filepath.Rel(b.Root, filepath.Join(dir, f)); err == nil {
					lockfile = rel
				}
				break
			}
		}
		if lockfile != "" || filepath.Dir(dir) == dir {
			break
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	return map[string]any{
		"packageJson": map[string]any{
			"name":            pkg.Name,
			"version":         pkg.Version,
			"dependencies":    orEmptyMap(pkg.Dependencies),
			"devDependencies": orEmptyMap(pkg.DevDependencies),
		},
		"lockfile":      lockfile,
		"localPackages": local,
	}
}

func orEmpty(v []map[string]any) []map[string]any {
	if v == nil {
		return []map[string]any{}
	}
	return v
}

func orEmptyStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func orEmptyMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
