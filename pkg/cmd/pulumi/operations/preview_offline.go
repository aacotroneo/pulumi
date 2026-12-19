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
	"time"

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
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/contract"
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
	// Type errors are the compiler's job; offline previews only need to run the program.
	if _, set := os.LookupEnv("PULUMI_NODEJS_TRANSPILE_ONLY"); !set {
		_ = os.Setenv("PULUMI_NODEJS_TRANSPILE_ONLY", "true")
	}

	fixturesFile := a.fixturesFile
	if fixturesFile == "" {
		fixturesFile = filepath.Join(a.root, offline.FixturesFile)
	}
	fixtures, err := offline.ReadFixtures(fixturesFile)
	if err != nil {
		return err
	}

	// What the program's SDK needs from the fixtures: values for offlineValue, unit-test mocks, and whether the program
	// may reach the network.
	if len(fixtures.Values) > 0 {
		b, err := json.Marshal(fixtures.Values)
		if err != nil {
			return fmt.Errorf("fixtures values: %w", err)
		}
		_ = os.Setenv("PULUMI_OFFLINE_VALUES", string(b))
	}
	if fixtures.Mocks != "" {
		mocks := fixtures.Mocks
		if !filepath.IsAbs(mocks) {
			mocks = filepath.Join(filepath.Dir(fixturesFile), mocks)
		}
		_ = os.Setenv("PULUMI_OFFLINE_MOCKS", mocks)
	}
	if fixtures.AllowNetwork {
		_ = os.Setenv("PULUMI_OFFLINE_ALLOW_NETWORK", "true")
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

	// What the program's SDK records about the program, for policies that check code: stack policies see it on the
	// root Stack resource.
	sdkContext, err := os.CreateTemp("", "pulumi-offline-context-*.json")
	if err != nil {
		return err
	}
	contract.IgnoreClose(sdkContext)
	defer os.Remove(sdkContext.Name())
	_ = os.Setenv("PULUMI_OFFLINE_CONTEXT_FILE", sdkContext.Name())
	builder := &offline.ContextBuilder{
		Project: a.proj, Root: a.root, Stack: stackName.String(), StackConfigPath: path, SDKFile: sdkContext.Name(),
	}
	deploy.OfflineStackContext = builder.Build
	defer func() { deploy.OfflineStackContext = nil }()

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
	// With --json, the offline report replaces the preview's own JSON.
	jsonReport := displayOpts.JSONDisplay || displayOpts.SummaryJSON
	if jsonReport {
		displayOpts.JSONDisplay, displayOpts.SummaryJSON = false, false
		displayOpts.IsInteractive, displayOpts.SuppressProgress = false, true
		displayOpts.Stdout, displayOpts.Stderr = io.Discard, io.Discard
	} else {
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
	findings := &offlineFindings{
		positions: map[resource.URN]string{}, resources: map[resource.URN]bool{}, errors: []string{}, report: report,
	}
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
	start := time.Now()
	_, _, updateErr := engine.Update(update, engineCtx, opts, true)
	took := time.Since(start)

	<-displayDone
	scope.Close()
	close(engineEvents)
	<-eventsDone
	close(displayEvents)
	if importEvents != nil {
		close(importEvents)
	}

	if jsonReport {
		if err := findings.writeJSON(out, stackName.String(), a.proj.Name.String(), took); err != nil {
			return err
		}
	} else {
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

// offlineFindings collects what an offline preview found: policy findings placed at the line that declared their
// resource (with identifiable unknowns named by the output they stand for), errors, and the side effects the
// program's SDK blocked.
type offlineFindings struct {
	mu        sync.Mutex
	report    *offline.Report
	positions map[resource.URN]string
	resources map[resource.URN]bool
	list      []engine.PolicyViolationEventPayload
	errors    []string
}

const offlineBlockedPrefix = "offline: blocked "

func (f *offlineFindings) observe(e engine.Event) engine.Event {
	switch p := e.Payload().(type) {
	case engine.ResourcePreEventPayload:
		f.mu.Lock()
		f.resources[p.Metadata.URN] = true
		f.mu.Unlock()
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
	case engine.DiagEventPayload:
		msg := strings.TrimSpace(colors.Never.Colorize(p.Message))
		if rest, ok := strings.CutPrefix(msg, offlineBlockedPrefix); ok {
			what, _, _ := strings.Cut(rest, ";")
			f.report.AddBlocked(what)
		} else if p.Severity == diag.Error && !p.Ephemeral {
			f.mu.Lock()
			f.errors = append(f.errors, msg)
			f.mu.Unlock()
		}
	}
	return e
}

// offlineLocation turns a source position ("project:///src/app.ts#12,5") into "src/app.ts:12".
func offlineLocation(pos string) string {
	pos = strings.TrimPrefix(pos, "project:///")
	path, frag, _ := strings.Cut(pos, "#")
	line, _, _ := strings.Cut(frag, ",")
	if line == "" {
		return path
	}
	return path + ":" + line
}

// isUndecided is true for the result a policy reports when it reads a value only a deployment knows.
func isUndecided(p engine.PolicyViolationEventPayload) bool {
	return strings.Contains(p.Message, "can't run policy")
}

// where places a finding: a policy can point at a line itself ("<urn>#file:line"), else it's the line that declared
// the resource; findings on the stack have no line.
func (f *offlineFindings) where(urn resource.URN) (resource.URN, string) {
	if base, loc, ok := strings.Cut(string(urn), "#"); ok {
		return resource.URN(base), loc
	}
	if pos, ok := f.positions[urn]; ok && urn.Type() != resource.RootStackType {
		return urn, offlineLocation(pos)
	}
	return urn, ""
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
		urn, loc := f.where(p.ResourceURN)
		if loc == "" {
			loc = "(stack)"
		}
		level := string(p.EnforcementLevel)
		if isUndecided(p) {
			level = "undecided"
		}
		rows = append(rows, row{loc, fmt.Sprintf("[%s] %s  %s", level, p.PolicyName, urn.Name())})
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

type offlineJSONFinding struct {
	URN               string `json:"urn"`
	Type              string `json:"type"`
	Name              string `json:"name"`
	File              string `json:"file,omitempty"`
	Line              int    `json:"line,omitempty"`
	PolicyPack        string `json:"policyPack"`
	PolicyPackVersion string `json:"policyPackVersion"`
	Policy            string `json:"policy"`
	EnforcementLevel  string `json:"enforcementLevel"`
	Severity          string `json:"severity,omitempty"`
	Message           string `json:"message"`
}

func (f *offlineFindings) writeJSON(out io.Writer, stack, project string, took time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	findings, undecided := []offlineJSONFinding{}, []offlineJSONFinding{}
	for _, p := range f.list {
		urn, loc := f.where(p.ResourceURN)
		file, line := splitLocation(loc)
		j := offlineJSONFinding{
			URN: string(urn), File: file, Line: line,
			PolicyPack: p.PolicyPackName, PolicyPackVersion: p.PolicyPackVersion, Policy: p.PolicyName,
			EnforcementLevel: string(p.EnforcementLevel), Severity: string(p.Severity),
			Message: strings.TrimSpace(colors.Never.Colorize(p.Message)),
		}
		if urn.IsValid() {
			j.Type, j.Name = string(urn.Type()), urn.Name()
		}
		if isUndecided(p) {
			undecided = append(undecided, j)
		} else {
			findings = append(findings, j)
		}
	}
	doc := map[string]any{
		"stack":     stack,
		"project":   project,
		"resources": len(f.resources),
		"findings":  findings,
		"undecided": undecided,
		"offline":   f.report.Summary(),
		"errors":    f.errors,
		"timingMs":  took.Milliseconds(),
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

func splitLocation(loc string) (string, int) {
	i := strings.LastIndex(loc, ":")
	if i < 0 {
		return loc, 0
	}
	n, err := strconv.Atoi(loc[i+1:])
	if err != nil {
		return loc, 0
	}
	return loc[:i], n
}
