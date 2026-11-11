// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command nebula is the CLI for inspecting, formatting, and diffing
// ntnodegraph specifications.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/pflag"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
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
  fmt [--json] [-w] [file]   Parse and emit canonical diff-stable YAML (or JSON)
  diff [--json] <a.yaml> <b.yaml>
                             Compute structural diff between two graph specs
  schema                     Print canonical JSON Schema v1 (Draft 2020-12)
  version                    Print version`)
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
