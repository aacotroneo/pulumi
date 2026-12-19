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

package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/types/known/structpb"

	pkgresource "github.com/pulumi/pulumi/pkg/v3/resource"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/sig"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
)

// Identifiable unknowns (offline previews).
//
// SDKs that report output sources send each unknown input as an output value that says which resource output it is
// ({"source": {"urn", "property"}}), or how it was built from outputs ({"template": {"concat": parts}} or
// {"template": {"json": value}}). In an offline preview, the engine replaces each such value with a stable text that
// names the output, "output-<hash of the URN>.<property>", before anything else sees the inputs. The same output then
// compares equal wherever the program used it, so policies can join resources (`rule.securityGroupId === group.id`)
// before anything exists. A string built from outputs becomes its text with each output named that way, and a JSON
// document its JSON. An unknown with no source stays unknown.

// IdentifiableUnknownsEnabled is true when the engine names unknown outputs: in offline previews.
func IdentifiableUnknownsEnabled() bool {
	return os.Getenv("PULUMI_OFFLINE") == "true"
}

type identifiableUnknowns struct {
	mu    sync.Mutex
	names map[string]string // ref -> "name.property", for messages
	read  map[string]bool   // "urn\x00property" outputs that some input refers to
}

var unknowns = &identifiableUnknowns{names: map[string]string{}, read: map[string]bool{}}

// OutputRef names an unknown output: the given property of the resource with the given URN.
func OutputRef(urn resource.URN, prop string) string {
	sum := sha256.Sum256([]byte(urn))
	return "output-" + hex.EncodeToString(sum[:8]) + "." + prop
}

func (u *identifiableUnknowns) ref(urn, prop string) string {
	ref := OutputRef(resource.URN(urn), prop)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.read[urn+"\x00"+prop] = true
	if _, ok := u.names[ref]; !ok {
		name := urn
		if resource.URN(urn).IsValid() {
			name = resource.URN(urn).Name()
		}
		u.names[ref] = name + "." + prop
	}
	return ref
}

// rewriteIdentifiableUnknowns returns obj with each identifiable unknown replaced by its text, or nil if there were
// none.
func rewriteIdentifiableUnknowns(obj *structpb.Struct) *structpb.Struct {
	if obj == nil {
		return nil
	}
	m := obj.AsMap()
	changed := false
	out := unknowns.rewrite(m, &changed)
	if !changed {
		return nil
	}
	s, err := structpb.NewStruct(out.(map[string]any))
	if err != nil {
		return nil
	}
	return s
}

func sigOf(m map[string]any) string {
	s, _ := m[resource.SigKey].(string)
	return s
}

func (u *identifiableUnknowns) rewrite(v any, changed *bool) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = u.rewrite(e, changed)
		}
		return out
	case map[string]any:
		switch sigOf(v) {
		case resource.OutputValueSig:
			if _, known := v["value"]; known {
				return v
			}
			if s, ok := u.resolve(v); ok {
				*changed = true
				out := map[string]any{resource.SigKey: resource.OutputValueSig, "value": s}
				if deps, ok := v["dependencies"]; ok {
					out["dependencies"] = deps
				}
				if secret, ok := v["secret"]; ok {
					out["secret"] = secret
				}
				return out
			}
			return v
		case "":
			out := make(map[string]any, len(v))
			for k, e := range v {
				out[k] = u.rewrite(e, changed)
			}
			return out
		case resource.SecretSig:
			out := maps.Clone(v)
			out["value"] = u.rewrite(v["value"], changed)
			return out
		}
	}
	return v
}

func resourceRefText(v map[string]any) (string, bool) {
	if id, ok := v["id"].(string); ok && id != "" && id != sig.UnknownStringValue {
		return id, true
	}
	if urn, ok := v["urn"].(string); ok && urn != "" {
		return urn, true
	}
	return "", false
}

// resolve is the text of an unknown output value: its output's ref, or the text of the template it was built from.
func (u *identifiableUnknowns) resolve(ov map[string]any) (string, bool) {
	if s, ok := ov["source"].(map[string]any); ok {
		urn, _ := s["urn"].(string)
		prop, _ := s["property"].(string)
		if prop != "" && urn != "" {
			return u.ref(urn, prop), true
		}
	}
	t, ok := ov["template"].(map[string]any)
	if !ok {
		return "", false
	}
	if parts, ok := t["concat"].([]any); ok {
		var sb strings.Builder
		for _, p := range parts {
			s, ok := u.partText(p)
			if !ok {
				return "", false
			}
			sb.WriteString(s)
		}
		return sb.String(), true
	}
	if j, ok := t["json"]; ok {
		tree, ok := u.jsonTree(j)
		if !ok {
			return "", false
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(tree); err != nil {
			return "", false
		}
		return strings.TrimSuffix(buf.String(), "\n"), true
	}
	return "", false
}

func isUnknownValue(v any) bool {
	s, ok := v.(string)
	return ok && s == sig.UnknownStringValue
}

// partText is a concat part as JavaScript's String() gives it.
func (u *identifiableUnknowns) partText(p any) (string, bool) {
	if isUnknownValue(p) {
		return "", false
	}
	switch p := p.(type) {
	case nil:
		return "null", true
	case string:
		return p, true
	case bool:
		return strconv.FormatBool(p), true
	case float64:
		return jsNumber(p), true
	case []any:
		ss := make([]string, len(p))
		for i, e := range p {
			if e == nil {
				continue
			}
			s, ok := u.partText(e)
			if !ok {
				return "", false
			}
			ss[i] = s
		}
		return strings.Join(ss, ","), true
	case map[string]any:
		switch sigOf(p) {
		case resource.OutputValueSig:
			if val, known := p["value"]; known {
				return u.partText(val)
			}
			return u.resolve(p)
		case resource.SecretSig:
			return u.partText(p["value"])
		case resource.ResourceReferenceSig:
			return resourceRefText(p)
		}
		return "[object Object]", true
	}
	return "", false
}

func (u *identifiableUnknowns) jsonTree(v any) (any, bool) {
	if isUnknownValue(v) {
		return nil, false
	}
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			ev, ok := u.jsonTree(e)
			if !ok {
				return nil, false
			}
			out[i] = ev
		}
		return out, true
	case map[string]any:
		switch sigOf(v) {
		case resource.OutputValueSig:
			if val, known := v["value"]; known {
				return u.jsonTree(val)
			}
			return u.resolve(v)
		case resource.SecretSig:
			return u.jsonTree(v["value"])
		case resource.ResourceReferenceSig:
			return resourceRefText(v)
		}
		out := make(map[string]any, len(v))
		for k, e := range v {
			ev, ok := u.jsonTree(e)
			if !ok {
				return nil, false
			}
			out[k] = ev
		}
		return out, true
	}
	return v, true
}

func jsNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// withStackOutputs is what stack policies see of a custom resource that nothing deployed: its outputs, plus its `id`
// and every output another resource reads, as their refs.
func withStackOutputs(urn resource.URN, custom bool, outputs property.Map) property.Map {
	if !custom {
		return outputs
	}
	m := outputs.AsMap()
	if _, has := m["id"]; !has {
		m["id"] = property.New(OutputRef(urn, "id"))
	}
	unknowns.mu.Lock()
	var reads []string
	prefix := string(urn) + "\x00"
	for k := range unknowns.read {
		if prop, ok := strings.CutPrefix(k, prefix); ok {
			reads = append(reads, prop)
		}
	}
	unknowns.mu.Unlock()
	for _, prop := range reads {
		if v, has := m[prop]; !has || v.IsComputed() {
			m[prop] = property.New(OutputRef(urn, prop))
		}
	}
	return property.NewMap(m)
}

var outputRefPattern = regexp.MustCompile(`output-[0-9a-f]{16}\.[A-Za-z0-9_.]+`)

// DescribeOutputRefs replaces the refs in a policy's message with the outputs they stand for: "<output group.id>".
func DescribeOutputRefs(msg string) string {
	if !strings.Contains(msg, "output-") {
		return msg
	}
	unknowns.mu.Lock()
	defer unknowns.mu.Unlock()
	return outputRefPattern.ReplaceAllStringFunc(msg, func(ref string) string {
		for end := len(ref); end > 0; end = strings.LastIndexByte(ref[:end], '.') {
			if n, ok := unknowns.names[ref[:end]]; ok {
				return "<output " + n + ">" + ref[end:]
			}
		}
		return ref
	})
}

// stackPolicyProperties is what stack policies see of a resource: its outputs, and in an offline preview, its id and
// the outputs other resources read, as identifiable unknowns.
//
// Nothing is deployed in an offline preview, so a resource's inputs are all there is to it (mock providers only echo
// them back): stack policies see the inputs, for components too, whose outputs are what they register.
func stackPolicyProperties(v *pkgresource.State) property.Map {
	if !IdentifiableUnknownsEnabled() {
		return resource.FromResourcePropertyMap(v.Outputs)
	}
	return policyView(withStackOutputs(v.URN, v.Custom, resource.FromResourcePropertyMap(v.Inputs)))
}

// offlineRefPattern matches text that names an unknown output: an identifiable unknown, or a string built from one.
var offlineRefPattern = regexp.MustCompile(`output-[0-9a-f]{16}\.`)

// policyView is what policies see of a resource's properties. With PULUMI_OFFLINE_REFS=unknown (an experiment, for
// packs that don't know identifiable unknowns), each one is shown as a plain unknown, as a normal preview shows it.
func policyView(m property.Map) property.Map {
	if !IdentifiableUnknownsEnabled() || os.Getenv("PULUMI_OFFLINE_REFS") != "unknown" {
		return m
	}
	return hideOfflineRefs(property.New(m)).AsMap()
}

func hideOfflineRefs(v property.Value) property.Value {
	switch {
	case v.IsString() && offlineRefPattern.MatchString(v.AsString()):
		return property.New(property.Computed).WithSecret(v.IsSecret())
	case v.IsMap():
		out := map[string]property.Value{}
		for k, e := range v.AsMap().All() {
			out[k] = hideOfflineRefs(e)
		}
		return property.New(out).WithSecret(v.IsSecret())
	case v.IsArray():
		out := make([]property.Value, 0, v.AsArray().Len())
		for _, e := range v.AsArray().All() {
			out = append(out, hideOfflineRefs(e))
		}
		return property.New(out).WithSecret(v.IsSecret())
	}
	return v
}

// OfflineStackContext, when set in an offline preview, builds what stack policies see about the program on the root
// Stack resource, under "scan": where each resource was declared, its options, the program's config reads and
// imports. It gets the stack's resources as the engine has them.
var OfflineStackContext func(states []*pkgresource.State) map[string]any

func addOfflineStackContext(resources []plugin.AnalyzerStackResource, states []*pkgresource.State) {
	if OfflineStackContext == nil || !IdentifiableUnknownsEnabled() {
		return
	}
	for i := range resources {
		if resources[i].Type != resource.RootStackType {
			continue
		}
		ctx := OfflineStackContext(states)
		if ctx == nil {
			return
		}
		m := resources[i].Properties.AsMap()
		m["scan"] = resource.FromResourcePropertyValue(resource.NewPropertyValue(ctx))
		resources[i].Properties = property.NewMap(m)
		return
	}
}
