// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package main

import (
	"fmt"
	"syscall/js"

	"nimbleterminal.dev/nebula/internal/nodegraph"
)

func exportCanonicalYAML(spec *nodegraph.Spec, data []byte) (string, error) {
	filename := "graph.yaml"
	if spec != nil && spec.Name != "" {
		filename = spec.Name + ".yaml"
	}

	global := js.Global()

	// Persist in browser localStorage when available (guarded against sandboxed iframe SecurityError).
	stored := false
	func() {
		defer func() { _ = recover() }()
		if ls := global.Get("localStorage"); ls.Type() == js.TypeObject {
			ls.Call("setItem", "nebula:spec:"+filename, string(data))
			stored = true
		}
	}()

	// Trigger browser file download when DOM document + Blob + URL.createObjectURL exist.
	downloaded := false
	doc := global.Get("document")
	blobCtor := global.Get("Blob")
	urlObj := global.Get("URL")
	if doc.Type() == js.TypeObject && blobCtor.Type() == js.TypeFunction && (urlObj.Type() == js.TypeObject || urlObj.Type() == js.TypeFunction) {
		func() {
			defer func() { _ = recover() }()
			parts := global.Get("Array").New(string(data))
			opts := global.Get("Object").New()
			opts.Set("type", "application/yaml;charset=utf-8")
			blob := blobCtor.New(parts, opts)
			href := urlObj.Call("createObjectURL", blob)
			link := doc.Call("createElement", "a")
			link.Set("href", href)
			link.Set("download", filename)
			if body := doc.Get("body"); body.Type() == js.TypeObject {
				body.Call("appendChild", link)
				link.Call("click")
				body.Call("removeChild", link)
			} else {
				link.Call("click")
			}
			urlObj.Call("revokeObjectURL", href)
			downloaded = true
		}()
	}

	switch {
	case downloaded && stored:
		return fmt.Sprintf("Downloaded %s & saved to localStorage (%d B)", filename, len(data)), nil
	case downloaded:
		return fmt.Sprintf("Downloaded canonical YAML -> %s (%d B)", filename, len(data)), nil
	case stored:
		return fmt.Sprintf("Saved canonical YAML to localStorage (%d B)", len(data)), nil
	default:
		return fmt.Sprintf("Canonical YAML ready in memory (%s, %d B)", filename, len(data)), nil
	}
}
