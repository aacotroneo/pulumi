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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/sig"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
)

const (
	groupURN  = "urn:pulumi:dev::proj::aws:ec2/securityGroup:SecurityGroup::group"
	bucketURN = "urn:pulumi:dev::proj::aws:s3/bucket:Bucket::bucket"
)

func outputFrom(urn, prop string) map[string]any {
	return map[string]any{
		sig.Key:        sig.OutputValue,
		"dependencies": []any{urn},
		"source":       map[string]any{"urn": urn, "property": prop},
	}
}

func TestRewriteIdentifiableUnknowns(t *testing.T) {
	t.Parallel()

	obj, err := structpb.NewStruct(map[string]any{
		"securityGroupId": outputFrom(groupURN, "id"),
		"name":            "known",
		"plain":           map[string]any{sig.Key: sig.OutputValue},
		"url": map[string]any{
			sig.Key: sig.OutputValue,
			"template": map[string]any{"concat": []any{
				"https://", outputFrom(bucketURN, "bucketDomainName"), "/index.html",
			}},
		},
		"policy": map[string]any{
			sig.Key: sig.OutputValue,
			"template": map[string]any{"json": map[string]any{
				"Resource": outputFrom(bucketURN, "arn"),
			}},
		},
	})
	require.NoError(t, err)

	out := rewriteIdentifiableUnknowns(obj)
	require.NotNil(t, out)
	m := out.AsMap()

	value := func(k string) any { return m[k].(map[string]any)["value"] }
	assert.Equal(t, OutputRef(groupURN, "id"), value("securityGroupId"))
	assert.Equal(t, "https://"+OutputRef(bucketURN, "bucketDomainName")+"/index.html", value("url"))
	assert.Equal(t, `{"Resource":"`+OutputRef(bucketURN, "arn")+`"}`, value("policy"))
	assert.Equal(t, "known", m["name"])
	// An unknown with no source stays unknown.
	_, known := m["plain"].(map[string]any)["value"]
	assert.False(t, known)

	// The same output has the same name wherever it's used, and messages name it.
	assert.Equal(t, "<output group.id> is open", DescribeOutputRefs(OutputRef(groupURN, "id")+" is open"))

	// Stack policies see the id, and the outputs other resources read, of resources nothing deployed.
	props := withStackOutputs(bucketURN, true, property.NewMap(map[string]property.Value{
		"bucket": property.New("my-bucket"),
	}))
	assert.Equal(t, OutputRef(bucketURN, "id"), props.Get("id").AsString())
	assert.Equal(t, OutputRef(bucketURN, "arn"), props.Get("arn").AsString())
	assert.Equal(t, "my-bucket", props.Get("bucket").AsString())
}

func TestRewriteIdentifiableUnknownsUnchanged(t *testing.T) {
	t.Parallel()

	obj, err := structpb.NewStruct(map[string]any{"name": "known", "plain": map[string]any{sig.Key: sig.OutputValue}})
	require.NoError(t, err)
	assert.Nil(t, rewriteIdentifiableUnknowns(obj))
	assert.Nil(t, rewriteIdentifiableUnknowns(nil))
}

func TestLocatedStackViolations(t *testing.T) {
	stack := resource.URN("urn:pulumi:dev::proj::pulumi:pulumi:Stack::proj-dev")
	inStack := func(u resource.URN) bool { return u == stack }

	t.Setenv("PULUMI_OFFLINE", "")
	assert.Equal(t, stack, resolveStackPolicyViolationURN(stack+"#index.ts:3", stack, inStack))

	t.Setenv("PULUMI_OFFLINE", "true")
	assert.Equal(t, stack+"#index.ts:3", resolveStackPolicyViolationURN(stack+"#index.ts:3", stack, inStack))
	assert.Equal(t, stack, resolveStackPolicyViolationURN("urn:pulumi:dev::proj::x:y:Z::gone", stack, inStack))
}
