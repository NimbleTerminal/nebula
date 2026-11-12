// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Command buildwasm deterministically compiles Nebula's WASI preview 1 guest
// modules and writes reproducible gzip-compressed .wasm.gz artifacts.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type target struct {
	pkg string
	out string
}

var targets = []target{
	{
		pkg: "./internal/wasmguests/hn-typesetter",
		out: "nodes/wasmdata/hn_typesetter.wasm.gz",
	},
	{
		pkg: "./internal/wasmguests/testprobe",
		out: "testdata/testprobe.wasm.gz",
	},
}

func main() {
	checkOnly := flag.Bool("check", false, "Verify tracked .wasm.gz artifacts match a clean rebuild")
	flag.Parse()

	if err := run(*checkOnly); err != nil {
		fmt.Fprintln(os.Stderr, "buildwasm:", err)
		os.Exit(1)
	}
}

func run(checkOnly bool) error {
	tmpDir, err := os.MkdirTemp("", "nebula-buildwasm-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	for i, t := range targets {
		rawOut := filepath.Join(tmpDir, fmt.Sprintf("guest-%d.wasm", i))
		cmd := exec.Command(
			"go",
			"build",
			"-buildmode=c-shared",
			"-trimpath",
			"-buildvcs=false",
			"-ldflags=-s -w -buildid=",
			"-o", rawOut,
			t.pkg,
		)
		cmd.Env = append(os.Environ(),
			"GOOS=wasip1",
			"GOARCH=wasm",
			"CGO_ENABLED=0",
			"GOWORK=off",
		)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("compile %s: %w", t.pkg, err)
		}

		wasmBytes, err := os.ReadFile(rawOut)
		if err != nil {
			return err
		}
		gzBytes, err := deterministicGzip(wasmBytes)
		if err != nil {
			return err
		}

		sum := sha256.Sum256(wasmBytes)
		if checkOnly {
			existing, err := os.ReadFile(t.out)
			if err != nil {
				return fmt.Errorf("read %s: %w", t.out, err)
			}
			if !bytes.Equal(existing, gzBytes) {
				return fmt.Errorf("%s is out of date (run `task wasm-guests`)", t.out)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(t.out), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(t.out, gzBytes, 0o644); err != nil {
			return err
		}
		fmt.Printf(
			"built %-38s raw=%dB gz=%dB sha256=%s\n",
			t.out,
			len(wasmBytes),
			len(gzBytes),
			hex.EncodeToString(sum[:16]),
		)
	}
	return nil
}

func deterministicGzip(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	zw.Name = ""
	zw.Comment = ""
	zw.ModTime = time.Time{}
	zw.OS = 255
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
