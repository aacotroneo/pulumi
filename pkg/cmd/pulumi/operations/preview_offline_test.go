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

package operations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfflineStack(t *testing.T) {
	t.Parallel()

	stack, org, err := offlineStack("dev")
	require.NoError(t, err)
	assert.Equal(t, "dev", stack.String())
	assert.Equal(t, "organization", org.String())

	stack, org, err = offlineStack("acme/network/prod")
	require.NoError(t, err)
	assert.Equal(t, "prod", stack.String())
	assert.Equal(t, "acme", org.String())
}

func TestOfflineLocation(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "src/app.ts:12", offlineLocation("project:///src/app.ts#12,5"))
	assert.Equal(t, "index.js:3", offlineLocation("project:///index.js#3"))
	path, line := splitLocation("index.ts:109")
	assert.Equal(t, "index.ts", path)
	assert.Equal(t, 109, line)
}

func TestOfflineRejectsStatefulFlags(t *testing.T) {
	t.Parallel()

	cmd := NewPreviewCmd(nil)
	require.NoError(t, cmd.ParseFlags([]string{"--offline", "--refresh"}))
	err := validateOfflineFlags(cmd)
	assert.ErrorContains(t, err, "--refresh can't be used with --offline")

	cmd = NewPreviewCmd(nil)
	require.NoError(t, cmd.ParseFlags([]string{"--offline", "--diff"}))
	require.NoError(t, validateOfflineFlags(cmd))
}
