// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command nebula is the CLI for inspecting, formatting, validating, diffing,
// and executing ntnodegraph specifications on the Nebula runtime.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/pflag"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/mcp"
	"nimbleterminal.dev/nebula/nodes"
	"nimbleterminal.dev/nebula/studio"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
)

// version is what `nebula version` and the MCP server report.
var version = func() string {
	info, _ := debug.ReadBuildInfo()
	return buildVersion(info)
}()

// buildVersion is the module version Go recorded in the binary: the release tag
// for a build of a tagged checkout, or "dev" when none was recorded.
func buildVersion(info *debug.BuildInfo) string {
	if info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	return info.Main.Version
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()
	os.Exit(runContext(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func teaProgramOptions(ctx context.Context, stdin io.Reader, stdout io.Writer) []tea.ProgramOption {
	opts := []tea.ProgramOption{
		tea.WithContext(ctx),
		tea.WithoutSignalHandler(),
	}
	// Omit tea.WithInput when stdin is the default os.Stdin so Bubble Tea's
	// native OpenTTY (/dev/tty) fallback engages if nebula is spawned in an
	// existing Rex block or wrapper with redirected/non-TTY stdin.
	if stdin != nil && stdin != os.Stdin {
		opts = append(opts, tea.WithInput(stdin))
	}
	if stdout != nil && stdout != os.Stdout {
		opts = append(opts, tea.WithOutput(stdout))
	}
	return opts
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runContext(context.Background(), args, stdin, stdout, stderr)
}

func runContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "nebula %s\n", version)
		return 0
	case "schema":
		_, _ = stdout.Write(nodegraph.SchemaV1JSON())
		return 0
	case "catalog":
		return runCatalog(args[1:], stdout, stderr)
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "run":
		return runGraph(ctx, args[1:], stdin, stdout, stderr)
	case "edit":
		return runEdit(ctx, args[1:], stdin, stdout, stderr)
	case "mcp":
		return runMCP(ctx, args[1:], stdin, stdout, stderr)
	case "fmt":
		return runFmt(args[1:], stdin, stdout, stderr)
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "nebula: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: nebula <command> [flags] [args]

Commands:
  run [flags] <spec.yaml>    Validate, authorize capabilities, and execute a graph
  edit [flags] <spec.yaml>   Launch interactive Nebula Studio visual node editor
  mcp [flags] [spec.yaml]    Serve Model Context Protocol (MCP) authoring & runtime tools
  validate [--json] <file>   Validate a graph spec against Nebula's node catalog
  catalog [--json]           List registered Nebula node types, ports, and capabilities
  fmt [--json] [-w] [file]   Parse and emit canonical diff-stable YAML (or JSON)
  diff [--json] <a> <b>      Compute structural diff between two graph specs
  schema                     Print canonical JSON Schema v1 (Draft 2020-12)
  version                    Print version`)
}

func runCatalog(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("catalog", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "Emit catalog as JSON")
	libFlags := fs.StringArray("lib", nil, "Load workspace subgraph component library directory (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "nebula catalog: unexpected positional arguments")
		return 2
	}

	cat, err := loadCatalogWithLibs(*libFlags)
	if err != nil {
		fmt.Fprintf(stderr, "nebula catalog: %v\n", err)
		return 1
	}
	if *asJSON {
		data, err := cat.SharedRegistry().CatalogJSON()
		if err != nil {
			fmt.Fprintf(stderr, "nebula catalog: %v\n", err)
			return 1
		}
		_, _ = stdout.Write(data)
		_, _ = fmt.Fprintln(stdout)
		return 0
	}

	for _, desc := range cat.Descriptors() {
		td := desc.TypeDef
		frameTag := ""
		if desc.FrameBound {
			frameTag = " [frame-bound]"
		}
		fmt.Fprintf(stdout, "%s%s — %s\n", td.ID, frameTag, td.Description)
		for _, in := range td.Inlets {
			temp := "cold"
			if desc.IsInletHot(in.Name) {
				temp = "hot"
			}
			req := ""
			if in.Required {
				req = ", required"
			}
			fmt.Fprintf(stdout, "  inlet  %-12s %-14s (%s%s)\n", in.Name, in.Type, temp, req)
		}
		for _, out := range td.Outlets {
			fmt.Fprintf(stdout, "  outlet %-12s %-14s\n", out.Name, out.Type)
		}
	}
	return 0
}

func loadCatalogWithLibs(libDirs []string) (*nebula.Catalog, error) {
	cat := nodes.DefaultCatalog()
	for _, dir := range libDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if _, err := nodes.LoadLibraryDir(cat, dir); err != nil {
			return nil, err
		}
	}
	return cat, nil
}

func firstNonEmptyDir(libDirs []string) string {
	for _, dir := range libDirs {
		if trimmed := strings.TrimSpace(dir); trimmed != "" {
			return filepath.Clean(trimmed)
		}
	}
	return ""
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("validate", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "Emit validation report as JSON")
	libFlags := fs.StringArray("lib", nil, "Load workspace subgraph component library directory (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "nebula validate: expected <spec-file>")
		return 2
	}

	cat, err := loadCatalogWithLibs(*libFlags)
	if err != nil {
		fmt.Fprintf(stderr, "nebula validate: %v\n", err)
		return 1
	}

	raw, err := os.ReadFile(filepath.Clean(fs.Arg(0)))
	if err != nil {
		fmt.Fprintf(stderr, "nebula validate: %v\n", err)
		return 1
	}
	spec, err := nodegraph.Parse(raw)
	if err != nil {
		fmt.Fprintf(stderr, "nebula validate: %v\n", err)
		return 1
	}
	report, err := nodegraph.Validate(spec, cat.SharedRegistry(), nodegraph.ValidateOptions{
		Backend: cat.BackendProfile(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "nebula validate: %v\n", err)
		return 1
	}
	if _, _, err := nodegraph.Flatten(spec, cat.SharedRegistry(), cat.Library(), nodegraph.FlattenOptions{
		Backend: cat.BackendProfile(),
	}); err != nil {
		fmt.Fprintf(stderr, "nebula validate: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		return 0
	}
	fmt.Fprintf(stdout, "valid: %s (nodes=%d edges=%d order=%v)\n",
		spec.Name, len(spec.Nodes), len(report.Edges), report.TopologicalOrder)
	return 0
}

func runGraph(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("run", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	capFlags := fs.StringArray("cap", nil, "Grant host capability (repeatable, e.g. --cap net:hacker-news.firebaseio.com --cap camera:video0)")
	libFlags := fs.StringArray("lib", nil, "Load workspace subgraph component library directory (repeatable)")
	allowPrivateNet := fs.Bool("allow-private-net", false, "Allow HTTP connections to loopback/private addresses")
	fps := fs.Float64("fps", nebula.DefaultFPS, "Frame clock frequency in Hz")
	duration := fs.Duration("duration", 0, "Optional maximum run duration (e.g. 2s)")
	once := fs.Bool("once", false, "Stop cleanly once reachable frame-bound surfaces complete their first render")
	inline := fs.Bool("inline", false, "Render directly to terminal stdout in-place without entering the alternate screen")
	watch := fs.Bool("watch", false, "Watch <spec-file> and hot-reload edits without restarting unaffected nodes")
	watchInterval := fs.Duration("watch-interval", nebula.DefaultWatchInterval, "Polling interval when --watch is enabled")
	gpuBackendStr := fs.String("gpu-backend", "auto", "GPU backend when --cap gpu is granted: auto, wgpu, or software")
	cameraWorker := fs.String("camera-worker", "", "Optional trusted ntcamera-worker executable path on Linux when --cap camera:* is granted")
	cameraStage := fs.String("camera-stage", "", "Optional trusted ntconfine-stage executable path on Linux when --cap camera:* is granted")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "nebula run: expected <spec-file>")
		return 2
	}
	if *watch && *once {
		fmt.Fprintln(stderr, "nebula run: --watch and --once cannot be combined")
		return 2
	}
	gpuBackend, err := nebula.ParseGPUBackendMode(*gpuBackendStr)
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 2
	}

	var grants []nodegraph.Capability
	for _, rawCap := range *capFlags {
		c, err := nodegraph.ParseCapability(rawCap)
		if err != nil {
			fmt.Fprintf(stderr, "nebula run: invalid --cap %q: %v\n", rawCap, err)
			return 2
		}
		grants = append(grants, c)
	}

	clk, err := nebula.NewTickerClock(*fps)
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 2
	}

	specPath := filepath.Clean(fs.Arg(0))
	raw, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 1
	}
	spec, err := nodegraph.Parse(raw)
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 1
	}

	cat, err := loadCatalogWithLibs(*libFlags)
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 1
	}

	policy := nebula.Policy{
		Grants:           grants,
		AllowPrivateNet:  *allowPrivateNet,
		GPUBackend:       gpuBackend,
		CameraWorkerPath: strings.TrimSpace(*cameraWorker),
		CameraStagePath:  strings.TrimSpace(*cameraStage),
	}

	if !*once && !*inline && isInteractiveTerminal(stdin, stdout) {
		return runGraphAltScreen(
			ctx,
			spec,
			specPath,
			raw,
			cat,
			policy,
			clk,
			*duration,
			*watch,
			*watchInterval,
			stdin,
			stdout,
			stderr,
		)
	}

	var errMu sync.Mutex
	logStderr := func(format string, a ...any) {
		errMu.Lock()
		defer errMu.Unlock()
		fmt.Fprintf(stderr, format, a...)
	}

	eng, err := nebula.NewEngine(spec, cat, nebula.EngineOptions{
		Policy:               policy,
		Clock:                clk,
		Output:               stdout,
		StopAfterFirstRender: *once,
		OnDiagnostic: func(d nebula.Diagnostic) {
			if d.Err != nil {
				logStderr("nebula [%s] node=%s: %s: %v\n", d.Level, d.NodeID, d.Message, d.Err)
			} else {
				logStderr("nebula [%s] node=%s: %s\n", d.Level, d.NodeID, d.Message)
			}
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "nebula run: %v\n", err)
		return 1
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	if *duration > 0 {
		var cancelDur context.CancelFunc
		runCtx, cancelDur = context.WithTimeout(runCtx, *duration)
		defer cancelDur()
	}

	var watchWG sync.WaitGroup
	if *watch {
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			_ = nebula.WatchSpecFile(runCtx, eng, specPath, nebula.WatchOptions{
				Interval:     *watchInterval,
				InitialBytes: raw,
				OnReload: func(rep nebula.ReloadReport) {
					logStderr(
						"nebula [reload] runtime_changed=%v kept=%d added=%d restarted=%d removed=%d\n",
						rep.RuntimeChanged,
						len(rep.KeptNodes),
						len(rep.AddedNodes),
						len(rep.RestartedNodes),
						len(rep.RemovedNodes),
					)
				},
				OnError: func(wErr error) {
					logStderr("nebula [reload-error] %v\n", wErr)
				},
			})
		}()
	}

	runErr := eng.Run(runCtx)
	cancelRun()
	watchWG.Wait()
	if runErr != nil {
		logStderr("nebula run: %v\n", runErr)
		return 1
	}
	return 0
}

func runEdit(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("edit", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	capFlags := fs.StringArray("cap", nil, "Grant host capability (repeatable, e.g. --cap net:hacker-news.firebaseio.com)")
	libFlags := fs.StringArray("lib", nil, "Load workspace subgraph component library directory (repeatable)")
	allowPrivateNet := fs.Bool("allow-private-net", false, "Allow HTTP connections to loopback/private addresses")
	fps := fs.Float64("fps", nebula.DefaultFPS, "Frame clock frequency in Hz")
	modeStr := fs.String("mode", "vector", "Canvas render mode: vector (Kitty/half-block) or grid (GraphemeGrid)")
	layoutStr := fs.String("layout", "split", "Initial studio layout: split, graph, or output")
	dirStr := fs.String("direction", "lr", "Auto-layout flow direction: lr (left-to-right) or tb (top-to-bottom)")
	colGap := fs.Float64("col-gap", editor.DefaultColumnGap, "Horizontal gap in world units between auto-layout columns")
	rowGap := fs.Float64("row-gap", editor.DefaultRowGap, "Vertical gap in world units between auto-layout sibling cards")
	newName := fs.String("new", "", "Create a new spec with this graph name if <spec-file> does not exist")
	showInspector := fs.Bool("inspector", true, "Open the right-hand node inspector panel")
	perfHUD := fs.Bool("perf-hud", false, "Show live frame/raster/present timing badge on the vector canvas")
	perfLogPath := fs.String("perf-log", "", "Write editor drag/raster/present JSONL telemetry and exit summary to file")
	benchDragSteps := fs.Int("bench-drag", 0, "Run automated N-step node-drag benchmark and exit cleanly")
	benchInterval := fs.Duration("bench-interval", 8*time.Millisecond, "Interval between synthetic drag motion events for --bench-drag")
	mcpListen := fs.String("mcp-listen", "", "Expose a loopback/unix MCP co-editing endpoint (e.g. 127.0.0.1:9777 or /tmp/nebula.sock)")
	gpuBackendStr := fs.String("gpu-backend", "auto", "GPU backend when --cap gpu is granted: auto, wgpu, or software")
	cameraWorker := fs.String("camera-worker", "", "Optional trusted ntcamera-worker executable path on Linux when --cap camera:* is granted")
	cameraStage := fs.String("camera-stage", "", "Optional trusted ntconfine-stage executable path on Linux when --cap camera:* is granted")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "nebula edit: expected <spec-file>")
		return 2
	}
	gpuBackend, err := nebula.ParseGPUBackendMode(*gpuBackendStr)
	if err != nil {
		fmt.Fprintf(stderr, "nebula edit: %v\n", err)
		return 2
	}

	var mode editor.RenderMode
	switch strings.ToLower(strings.TrimSpace(*modeStr)) {
	case "vector":
		mode = editor.RenderVector
	case "grid":
		mode = editor.RenderGrid
	default:
		fmt.Fprintf(stderr, "nebula edit: invalid --mode %q (expected vector or grid)\n", *modeStr)
		return 2
	}

	var layout studio.LayoutMode
	switch strings.ToLower(strings.TrimSpace(*layoutStr)) {
	case "split":
		layout = studio.LayoutSplit
	case "graph":
		layout = studio.LayoutGraphFull
	case "output":
		layout = studio.LayoutOutputFull
	default:
		fmt.Fprintf(stderr, "nebula edit: invalid --layout %q (expected split, graph, or output)\n", *layoutStr)
		return 2
	}

	graphLayout := editor.DefaultLayoutOptions()
	graphLayout.ColumnGap = *colGap
	graphLayout.RowGap = *rowGap
	switch strings.ToLower(strings.TrimSpace(*dirStr)) {
	case "lr", "left-to-right", "horizontal":
		graphLayout.Direction = editor.LayoutLeftToRight
	case "tb", "top-to-bottom", "vertical":
		graphLayout.Direction = editor.LayoutTopToBottom
	default:
		fmt.Fprintf(stderr, "nebula edit: invalid --direction %q (expected lr or tb)\n", *dirStr)
		return 2
	}

	var grants []nodegraph.Capability
	for _, rawCap := range *capFlags {
		c, err := nodegraph.ParseCapability(rawCap)
		if err != nil {
			fmt.Fprintf(stderr, "nebula edit: invalid --cap %q: %v\n", rawCap, err)
			return 2
		}
		grants = append(grants, c)
	}

	clk, err := nebula.NewTickerClock(*fps)
	if err != nil {
		fmt.Fprintf(stderr, "nebula edit: %v\n", err)
		return 2
	}

	specPath := filepath.Clean(fs.Arg(0))
	var spec *nodegraph.Spec
	raw, readErr := os.ReadFile(specPath)
	if readErr != nil {
		if os.IsNotExist(readErr) && strings.TrimSpace(*newName) != "" {
			spec, err = nodegraph.NewSpec(strings.TrimSpace(*newName))
			if err != nil {
				fmt.Fprintf(stderr, "nebula edit: invalid --new graph name: %v\n", err)
				return 2
			}
		} else {
			fmt.Fprintf(stderr, "nebula edit: %v\n", readErr)
			return 1
		}
	} else {
		spec, err = nodegraph.Parse(raw)
		if err != nil {
			fmt.Fprintf(stderr, "nebula edit: %v\n", err)
			return 1
		}
	}

	cat, err := loadCatalogWithLibs(*libFlags)
	if err != nil {
		fmt.Fprintf(stderr, "nebula edit: %v\n", err)
		return 1
	}
	persistLibDir := firstNonEmptyDir(*libFlags)

	var (
		perfFile *os.File
		perfMu   sync.Mutex
		perfHook func(editor.PerfEvent)
	)
	if strings.TrimSpace(*perfLogPath) != "" {
		f, fErr := os.Create(filepath.Clean(*perfLogPath))
		if fErr != nil {
			fmt.Fprintf(stderr, "nebula edit: --perf-log: %v\n", fErr)
			return 1
		}
		perfFile = f
		enc := json.NewEncoder(perfFile)
		perfHook = func(ev editor.PerfEvent) {
			perfMu.Lock()
			_ = enc.Encode(ev)
			perfMu.Unlock()
		}
	}

	editPolicy := nebula.Policy{
		Grants:           grants,
		AllowPrivateNet:  *allowPrivateNet,
		GPUBackend:       gpuBackend,
		CameraWorkerPath: strings.TrimSpace(*cameraWorker),
		CameraStagePath:  strings.TrimSpace(*cameraStage),
	}

	st, err := studio.New(ctx, studio.Config{
		InitialSpec:         spec,
		SpecPath:            specPath,
		Catalog:             cat,
		PersistLibraryDir:   persistLibDir,
		Policy:              editPolicy,
		Clock:               clk,
		Mode:                mode,
		Layout:              layout,
		GraphLayout:         graphLayout,
		OnPerfEvent:         perfHook,
		ShowPerfHUD:         *perfHUD,
		BenchDrag:           studio.BenchDragConfig{Steps: *benchDragSteps, Interval: *benchInterval},
		ShowInspector:       *showInspector,
		AutoTriggerOnReload: true,
	})
	if err != nil {
		if perfFile != nil {
			_ = perfFile.Close()
		}
		fmt.Fprintf(stderr, "nebula edit: %v\n", err)
		return 1
	}

	prog := tea.NewProgram(
		st,
		teaProgramOptions(ctx, stdin, stdout)...,
	)

	var (
		mcpBridge   *studio.RemoteBridge
		mcpListener *mcp.Listener
	)
	if strings.TrimSpace(*mcpListen) != "" {
		mcpBridge = studio.NewRemoteBridge(st)
		mcpBridge.BindProgram(prog.Send)
		mcpSrv, mErr := mcp.NewServer(mcp.Config{
			Version:           version,
			Catalog:           cat,
			PersistLibraryDir: persistLibDir,
			Policy:            editPolicy,
			Studio:            mcpBridge,
		})
		if mErr != nil {
			_ = st.Shutdown()
			if perfFile != nil {
				_ = perfFile.Close()
			}
			fmt.Fprintf(stderr, "nebula edit: --mcp-listen: %v\n", mErr)
			return 1
		}
		ln, lErr := mcp.ListenLoopback(ctx, *mcpListen, mcpSrv)
		if lErr != nil {
			mcpBridge.Close()
			_ = st.Shutdown()
			if perfFile != nil {
				_ = perfFile.Close()
			}
			fmt.Fprintf(stderr, "nebula edit: --mcp-listen: %v\n", lErr)
			return 1
		}
		mcpListener = ln
		st.SetStatusBanner("MCP live co-editing on " + ln.Addr())
	}

	_, progErr := prog.Run()
	if mcpBridge != nil {
		mcpBridge.Close()
	}
	if mcpListener != nil {
		_ = mcpListener.Close()
	}
	perfSummary := st.Editor().PerfStats()
	shutErr := st.Shutdown()
	if perfFile != nil {
		perfMu.Lock()
		_ = json.NewEncoder(perfFile).Encode(struct {
			Kind  string           `json:"kind"`
			Stats editor.PerfStats `json:"stats"`
		}{
			Kind:  "summary",
			Stats: perfSummary,
		})
		perfMu.Unlock()
		_ = perfFile.Close()
	}
	if progErr != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "nebula edit: %v\n", progErr)
		return 1
	}
	if shutErr != nil {
		fmt.Fprintf(stderr, "nebula edit: %v\n", shutErr)
		return 1
	}
	return 0
}

func runMCP(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("mcp", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	rootDir := fs.String("root", ".", "Confined workspace directory for reading and writing graph files")
	defaultSpec := fs.String("spec", "", "Optional default target spec file path within --root")
	connectAddr := fs.String("connect", "", "Attach stdio MCP stream to a running Nebula Studio listener (from nebula edit --mcp-listen)")
	capFlags := fs.StringArray("cap", nil, "Grant host capability for validate/run (repeatable, e.g. --cap net:hacker-news.firebaseio.com)")
	libFlags := fs.StringArray("lib", nil, "Load workspace subgraph component library directory (repeatable)")
	allowPrivateNet := fs.Bool("allow-private-net", false, "Allow HTTP connections to loopback/private addresses during run")
	gpuBackendStr := fs.String("gpu-backend", "auto", "GPU backend when --cap gpu is granted: auto, wgpu, or software")
	cameraWorker := fs.String("camera-worker", "", "Optional trusted ntcamera-worker executable path on Linux when --cap camera:* is granted")
	cameraStage := fs.String("camera-stage", "", "Optional trusted ntconfine-stage executable path on Linux when --cap camera:* is granted")
	maxRunDuration := fs.Duration("max-run-duration", mcp.DefaultRunTimeout, "Maximum execution timeout per MCP run call (max 15s)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "nebula mcp: expected at most one optional [spec.yaml] argument")
		return 2
	}
	gpuBackend, err := nebula.ParseGPUBackendMode(*gpuBackendStr)
	if err != nil {
		fmt.Fprintf(stderr, "nebula mcp: %v\n", err)
		return 2
	}

	if strings.TrimSpace(*connectAddr) != "" {
		if fs.NArg() > 0 || len(*capFlags) > 0 || len(*libFlags) > 0 {
			fmt.Fprintln(stderr, "nebula mcp: --connect attaches to an existing Studio session (set --cap/--lib on nebula edit instead)")
			return 2
		}
		if err := mcp.ConnectStdio(ctx, *connectAddr, stdin, stdout); err != nil {
			fmt.Fprintf(stderr, "nebula mcp: %v\n", err)
			return 1
		}
		return 0
	}

	targetSpec := strings.TrimSpace(*defaultSpec)
	if fs.NArg() == 1 {
		if targetSpec != "" {
			fmt.Fprintln(stderr, "nebula mcp: specify either --spec or a positional [spec.yaml], not both")
			return 2
		}
		targetSpec = fs.Arg(0)
	}

	var grants []nodegraph.Capability
	for _, rawCap := range *capFlags {
		c, err := nodegraph.ParseCapability(rawCap)
		if err != nil {
			fmt.Fprintf(stderr, "nebula mcp: invalid --cap %q: %v\n", rawCap, err)
			return 2
		}
		grants = append(grants, c)
	}

	srv, err := mcp.NewServer(mcp.Config{
		Version:       version,
		Catalog:       nodes.DefaultCatalog(),
		LibraryDirs:   *libFlags,
		WorkspaceRoot: *rootDir,
		DefaultSpec:   targetSpec,
		Policy: nebula.Policy{
			Grants:           grants,
			AllowPrivateNet:  *allowPrivateNet,
			GPUBackend:       gpuBackend,
			CameraWorkerPath: strings.TrimSpace(*cameraWorker),
			CameraStagePath:  strings.TrimSpace(*cameraStage),
		},
		MaxRunDuration: *maxRunDuration,
	})
	if err != nil {
		fmt.Fprintf(stderr, "nebula mcp: %v\n", err)
		return 1
	}

	if err := srv.ServeStdio(ctx, stdin, stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "nebula mcp: %v\n", err)
		return 1
	}
	return 0
}

func runFmt(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("fmt", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "Emit canonical JSON instead of YAML")
	writeInPlace := fs.BoolP("write", "w", false, "Write formatted output back to file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "nebula fmt: expected at most one input file (or stdin)")
		return 2
	}
	if *writeInPlace && (fs.NArg() == 0 || fs.Arg(0) == "-") {
		fmt.Fprintln(stderr, "nebula fmt: --write requires a file path")
		return 2
	}

	var (
		data []byte
		err  error
		path string
	)
	if fs.NArg() == 1 && fs.Arg(0) != "-" {
		path = filepath.Clean(fs.Arg(0))
		data, err = os.ReadFile(path)
	} else {
		data, err = io.ReadAll(io.LimitReader(stdin, int64(nodegraph.DefaultMaxSpecBytes)+1))
	}
	if err != nil {
		fmt.Fprintf(stderr, "nebula fmt: read: %v\n", err)
		return 1
	}

	spec, err := nodegraph.Parse(data)
	if err != nil {
		fmt.Fprintf(stderr, "nebula fmt: %v\n", err)
		return 1
	}

	var out []byte
	if *asJSON {
		out, err = nodegraph.MarshalJSON(spec)
	} else {
		out, err = nodegraph.MarshalYAML(spec)
	}
	if err != nil {
		fmt.Fprintf(stderr, "nebula fmt: marshal: %v\n", err)
		return 1
	}

	if *writeInPlace {
		if err := writeFilePreserveMode(path, out); err != nil {
			fmt.Fprintf(stderr, "nebula fmt: write: %v\n", err)
			return 1
		}
		return 0
	}
	_, _ = stdout.Write(out)
	return 0
}

func writeFilePreserveMode(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	if linfo, err := os.Lstat(path); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return os.WriteFile(path, data, perm)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".nebula-fmt-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func runDiff(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("diff", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "Emit structural diff as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "nebula diff: expected <before> <after>")
		return 2
	}

	beforeBytes, err := os.ReadFile(filepath.Clean(fs.Arg(0)))
	if err != nil {
		fmt.Fprintf(stderr, "nebula diff: %v\n", err)
		return 1
	}
	afterBytes, err := os.ReadFile(filepath.Clean(fs.Arg(1)))
	if err != nil {
		fmt.Fprintf(stderr, "nebula diff: %v\n", err)
		return 1
	}

	before, err := nodegraph.Parse(beforeBytes)
	if err != nil {
		fmt.Fprintf(stderr, "nebula diff: %s: %v\n", fs.Arg(0), err)
		return 1
	}
	after, err := nodegraph.Parse(afterBytes)
	if err != nil {
		fmt.Fprintf(stderr, "nebula diff: %s: %v\n", fs.Arg(1), err)
		return 1
	}

	d := nodegraph.Diff(before, after)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(d)
		return 0
	}

	if d.IsEmpty() {
		fmt.Fprintln(stdout, "no structural changes")
		return 0
	}
	fmt.Fprintf(stdout, "runtime_changes: %v\n", d.HasRuntimeChanges())
	if d.VersionChanged {
		fmt.Fprintf(stdout, "~ version: %d -> %d\n", before.Version, after.Version)
	}
	if d.ComponentVersionChanged {
		fmt.Fprintf(stdout, "~ component_version: %d -> %d\n", before.EffectiveComponentVersion(), after.EffectiveComponentVersion())
	}
	if d.NameChanged {
		fmt.Fprintf(stdout, "~ name: %s -> %s\n", before.Name, after.Name)
	}
	if d.DescriptionChanged {
		fmt.Fprintln(stdout, "~ description")
	}
	if d.InletsChanged {
		fmt.Fprintln(stdout, "~ inlets")
	}
	if d.OutletsChanged {
		fmt.Fprintln(stdout, "~ outlets")
	}
	if d.ParamsChanged {
		fmt.Fprintln(stdout, "~ params")
	}
	if d.GroupsChanged {
		fmt.Fprintln(stdout, "~ groups")
	}
	for _, id := range d.AddedNodes {
		fmt.Fprintf(stdout, "+ node %s\n", id)
	}
	for _, id := range d.RemovedNodes {
		fmt.Fprintf(stdout, "- node %s\n", id)
	}
	for _, m := range d.ModifiedNodes {
		fmt.Fprintf(
			stdout,
			"~ node %s (runtime=%v type=%v capabilities=%v ui=%v params=%v)\n",
			m.ID,
			m.RuntimeChanged(),
			m.TypeChanged,
			m.CapabilitiesChanged,
			m.UIChanged,
			m.ChangedParams,
		)
	}
	for _, e := range d.AddedEdges {
		fmt.Fprintf(stdout, "+ edge %s\n", formatDiffEdge(e))
	}
	for _, e := range d.RemovedEdges {
		fmt.Fprintf(stdout, "- edge %s\n", formatDiffEdge(e))
	}
	return 0
}

func formatDiffEdge(e nodegraph.EdgeSpec) string {
	if e.Kind != "" {
		return fmt.Sprintf("%s -> %s [kind=%s]", e.From, e.To, e.Kind)
	}
	return fmt.Sprintf("%s -> %s", e.From, e.To)
}
