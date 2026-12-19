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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/pulumi/pulumi/sdk/v3/go/common/esc"
	"github.com/spf13/cobra"

	"github.com/pulumi/pulumi/pkg/v3/backend"
	"github.com/pulumi/pulumi/pkg/v3/backend/display"
	"github.com/pulumi/pulumi/pkg/v3/backend/offline"
	"github.com/pulumi/pulumi/pkg/v3/cmd/pulumi/autonaming"
	cmdConfig "github.com/pulumi/pulumi/pkg/v3/cmd/pulumi/config"
	"github.com/pulumi/pulumi/pkg/v3/codegen/convert"
	"github.com/pulumi/pulumi/pkg/v3/codegen/schema"
	"github.com/pulumi/pulumi/pkg/v3/engine"
	pkghost "github.com/pulumi/pulumi/pkg/v3/host"
	"github.com/pulumi/pulumi/pkg/v3/resource/deploy"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	pkgWorkspace "github.com/pulumi/pulumi/pkg/v3/workspace"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"
	"github.com/pulumi/pulumi/sdk/v3/go/common/diag"
	"github.com/pulumi/pulumi/sdk/v3/go/common/diag/colors"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/config"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/cmdutil"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
)

// offlineRejectedFlags are preview flags that need state or Pulumi Cloud.
var offlineRejectedFlags = map[string]string{
	"refresh":           "there is no state to refresh",
	"run-program":       "there is no state to refresh",
	"expect-no-changes": "every resource is a create offline",
	"save-plan":         "a plan of creates would conflict with the stack's state",
	"replace":           "there is nothing to replace offline",
	"target-replace":    "there is nothing to replace offline",
	"remote":            "remote operations need Pulumi Cloud",
	"neo":               "Neo needs Pulumi Cloud",
	"coherence-window":  "coherence windows need Pulumi Cloud",
	"env":               "ESC environments need Pulumi Cloud",
}

type offlinePreviewArgs struct {
	cmd                  *cobra.Command
	proj                 *workspace.Project
	root                 string
	stackName            string
	configFile           string
	configArray          []string
	configPath           bool
	fixturesFile         string
	skipConfigValidation bool
	importFilePath       string
	displayOpts          display.Options
	engineOpts           engine.UpdateOptions
}

func validateOfflineFlags(cmd *cobra.Command) error {
	for name, why := range offlineRejectedFlags {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			return fmt.Errorf("--%s can't be used with --offline: %s", name, why)
		}
	}
	return nil
}

// offlineStack splits a stack name ("dev" or "org/project/dev") into the stack and the organization.
func offlineStack(name string) (tokens.StackName, tokens.Name, error) {
	org := "organization"
	parts := strings.Split(name, "/")
	if len(parts) == 3 {
		org = parts[0]
	}
	stack, err := tokens.ParseStackName(parts[len(parts)-1])
	if err != nil {
		return tokens.StackName{}, "", err
	}
	return stack, tokens.Name(org), nil
}

func offlineConfigValue(v any) (config.Value, error) {
	if s, ok := v.(string); ok {
		return config.NewValue(s), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return config.Value{}, err
	}
	return config.NewObjectValue(string(b)), nil
}

// runOfflinePreview runs a preview with no state, no backend and no cloud credentials. The program and the policy
// packs run as in any preview; providers are mocks and everything a deployment would fetch comes from local files.
func runOfflinePreview(ctx context.Context, a offlinePreviewArgs) error {
	if err := validateOfflineFlags(a.cmd); err != nil {
		return err
	}

	// Programs can tell they're offline, and nothing may download plugins.
	_ = os.Setenv("PULUMI_OFFLINE", "true")
	_ = os.Setenv("PULUMI_DISABLE_AUTOMATIC_PLUGIN_ACQUISITION", "true")

	fixturesFile := a.fixturesFile
	if fixturesFile == "" {
		fixturesFile = filepath.Join(a.root, offline.FixturesFile)
	}
	fixtures, err := offline.ReadFixtures(fixturesFile)
	if err != nil {
		return err
	}

	name := a.stackName
	if name == "" {
		name = fixtures.Stack
	}
	if name == "" {
		name = "dev"
	}
	stackName, org, err := offlineStack(name)
	if err != nil {
		return err
	}

	// The stack's config file, then fixtures, then --config: all in memory.
	path := a.configFile
	if path == "" {
		_, path, err = workspace.DetectProjectStackPath(stackName.Q())
		if err != nil {
			return err
		}
	}
	ps, err := workspace.LoadProjectStack(cmdutil.Diag(), a.proj, path)
	if err != nil {
		return fmt.Errorf("loading stack config: %w", err)
	}
	if ps.Environment != nil {
		cmdutil.Diag().Warningf(diag.Message("", "offline: the stack's ESC environments are skipped; "+
			"values they provide are missing"))
	}
	cfg := ps.Config
	if cfg == nil {
		cfg = config.Map{}
	}
	for k, v := range fixtures.Config {
		key, err := cmdConfig.ParseConfigKeyForProject(a.proj.Name, k, false)
		if err != nil {
			return fmt.Errorf("fixtures config %q: %w", k, err)
		}
		val, err := offlineConfigValue(v)
		if err != nil {
			return fmt.Errorf("fixtures config %q: %w", k, err)
		}
		cfg[key] = val
	}
	for _, kv := range a.configArray {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("--config %q: expected key=value", kv)
		}
		key, err := cmdConfig.ParseConfigKeyForProject(a.proj.Name, k, a.configPath)
		if err != nil {
			return err
		}
		cfg[key] = config.NewValue(v)
	}

	// Secrets are never decrypted offline: secure values read as placeholders.
	decrypter := config.NewBlindingDecrypter()
	encrypter := config.NopEncrypter
	if a.skipConfigValidation {
		err = pkgWorkspace.ApplyProjectConfig(ctx, stackName.String(), a.proj, esc.Value{}, cfg, encrypter, decrypter)
	} else {
		err = pkgWorkspace.ValidateStackConfigAndApplyProjectConfig(
			ctx, stackName.String(), a.proj, esc.Value{}, cfg, encrypter, decrypter)
	}
	if err != nil {
		return fmt.Errorf("validating stack config: %w", err)
	}

	autonamer, err := autonaming.ParseAutonamingConfig(autonaming.StackContext{
		Organization: org.String(),
		Project:      a.proj.Name.String(),
		Stack:        stackName.String(),
	}, cfg, decrypter)
	if err != nil {
		return fmt.Errorf("getting autonaming config: %w", err)
	}

	report := offline.NewReport()
	opts := a.engineOpts
	opts.Autonamer = autonamer
	opts.SkipPluginPreInstall = true
	opts.CloudCredentialEnv = map[string]string{}
	opts.HostFactory = func(
		ctx context.Context, d, statusD diag.Sink, debug plugin.DebugContext,
	) (plugin.Host, error) {
		inner, err := pkghost.New(ctx, d, statusD, debug, pkgWorkspace.EnsureLanguageInstalled,
			schema.NewLoaderServerFromContext, convert.NewMapperServerFromContext, nil)
		if err != nil {
			return nil, err
		}
		return offline.NewHost(inner, fixtures, report), nil
	}

	update := engine.UpdateInfo{
		Root:    a.root,
		Project: a.proj,
		Target: &deploy.Target{
			Name:               stackName,
			QualifiedStackName: tokens.QName(fmt.Sprintf("%s/%s/%s", org, a.proj.Name, stackName)),
			Organization:       org,
			Config:             cfg,
			Decrypter:          decrypter,
		},
	}

	out := a.cmd.OutOrStdout()
	displayOpts := a.displayOpts
	displayOpts.SuppressPermalink = true
	if !displayOpts.JSONDisplay && !displayOpts.SummaryJSON {
		fmt.Fprint(out, displayOpts.Color.Colorize(
			colors.SpecHeadline+fmt.Sprintf("Previewing offline (%s):", stackName)+colors.Reset+"\n"))
	}

	displayEvents := make(chan engine.Event)
	displayDone := make(chan bool)
	go display.ShowEvents("preview", apitype.PreviewUpdate, stackName, a.proj.Name, "",
		displayEvents, displayDone, displayOpts, true)

	var importEvents chan engine.Event
	var importFilePromise interface {
		Result(context.Context) (importFile, error)
	}
	if a.importFilePath != "" {
		importEvents = make(chan engine.Event)
		importFilePromise = buildImportFile(ctx, importEvents, encrypter)
	}

	engineEvents := make(chan engine.Event)
	scope := backend.CancellationScopes.NewScope(ctx, engineEvents, true)
	eventsDone := make(chan bool)
	findings := &offlineFindings{positions: map[resource.URN]string{}}
	go func() {
		for e := range engineEvents {
			e = findings.observe(e)
			displayEvents <- e
			if importEvents != nil {
				importEvents <- e
			}
		}
		close(eventsDone)
	}()

	engineCtx := &engine.Context{
		Cancel:          scope.Context(),
		Events:          engineEvents,
		BackendClient:   offline.NewBackendClient(fixtures, report),
		SnapshotManager: backend.NewSnapshotManager(backend.DiscardPersister{}, nil, nil, nil),
	}
	_, _, updateErr := engine.Update(update, engineCtx, opts, true)

	<-displayDone
	scope.Close()
	close(engineEvents)
	<-eventsDone
	close(displayEvents)
	if importEvents != nil {
		close(importEvents)
	}

	if !displayOpts.JSONDisplay && !displayOpts.SummaryJSON {
		findings.print(out, displayOpts.Color)
		lines := report.Lines()
		if len(lines) > 0 {
			fmt.Fprintln(out, displayOpts.Color.Colorize(colors.SpecHeadline+"Offline:"+colors.Reset))
			for _, l := range lines {
				fmt.Fprintln(out, "    "+l)
			}
		}
	}

	if updateErr != nil {
		return updateErr
	}
	if importFilePromise != nil {
		f, err := importFilePromise.Result(ctx)
		if err != nil {
			return err
		}
		out, err := os.Create(a.importFilePath)
		if err != nil {
			return err
		}
		return errors.Join(writeImportFile(f, out), out.Close())
	}
	return nil
}

// offlineFindings places each policy finding at the line that declared its resource, and names identifiable
// unknowns in messages by the output they stand for.
type offlineFindings struct {
	mu        sync.Mutex
	positions map[resource.URN]string
	list      []engine.PolicyViolationEventPayload
}

func (f *offlineFindings) observe(e engine.Event) engine.Event {
	switch p := e.Payload().(type) {
	case engine.ResourcePreEventPayload:
		if n := p.Metadata.New; n != nil && n.State != nil && n.State.SourcePosition != "" {
			f.mu.Lock()
			f.positions[p.Metadata.URN] = n.State.SourcePosition
			f.mu.Unlock()
		}
	case engine.PolicyViolationEventPayload:
		p.Message = deploy.DescribeOutputRefs(p.Message)
		f.mu.Lock()
		f.list = append(f.list, p)
		f.mu.Unlock()
		return engine.NewEvent(p)
	}
	return e
}

// location turns a source position ("project:///src/app.ts#12,5") into "src/app.ts:12".
func offlineLocation(pos string) string {
	pos = strings.TrimPrefix(pos, "project:///")
	path, frag, _ := strings.Cut(pos, "#")
	line, _, _ := strings.Cut(frag, ",")
	if line == "" {
		return path
	}
	return path + ":" + line
}

func (f *offlineFindings) print(out io.Writer, color colors.Colorization) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.list) == 0 {
		return
	}
	type row struct{ loc, text string }
	rows := make([]row, 0, len(f.list))
	for _, p := range f.list {
		loc := "(stack)"
		if pos, ok := f.positions[p.ResourceURN]; ok && p.ResourceURN.Type() != resource.RootStackType {
			loc = offlineLocation(pos)
		}
		text := fmt.Sprintf("[%s] %s  %s", p.EnforcementLevel, p.PolicyName, p.ResourceURN.Name())
		rows = append(rows, row{loc, text})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		pi, li := splitLocation(rows[i].loc)
		pj, lj := splitLocation(rows[j].loc)
		if pi != pj {
			return pi < pj
		}
		return li < lj
	})
	fmt.Fprintln(out, color.Colorize(colors.SpecHeadline+"Policy findings by location:"+colors.Reset))
	for _, r := range rows {
		fmt.Fprintf(out, "    %s  %s\n", r.loc, r.text)
	}
	fmt.Fprintln(out)
}

func splitLocation(loc string) (string, int) {
	path, line, ok := strings.Cut(loc, ":")
	if !ok {
		return loc, 0
	}
	n, _ := strconv.Atoi(line)
	return path, n
}
