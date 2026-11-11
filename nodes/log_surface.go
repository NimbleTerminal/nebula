// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"

	"nimbleterminal.dev/nebula"
	"nimbleterminal.dev/nebula/internal/nodegraph"
)

// LogSurfaceID is the node type identifier for the diagnostic log sink surface.
var LogSurfaceID = nodegraph.MustParseTypeID("surface/log@1")

// LogSurfaceDescriptor returns the NodeDescriptor for surface/log@1.
func LogSurfaceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          LogSurfaceID,
			Description: "Writes deterministic single-line summaries of arriving values to the host output.",
			Inlets: []nodegraph.PortDef{
				{Name: "in", Type: nodegraph.TypeAny, Required: true, Description: "Any typed value to log (hot)."},
			},
			Params: []nodegraph.ParamDef{
				{Name: "prefix", Type: nodegraph.ParamString, Default: "", Description: "Optional log line prefix."},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: func(init nebula.NodeInit) (nebula.Node, error) {
			return &logSurfaceNode{
				host:   init.Host,
				prefix: init.Params.String("prefix", ""),
			}, nil
		},
	}
}

type logSurfaceNode struct {
	host   nebula.HostServices
	prefix string
}

func (n *logSurfaceNode) OnInput(_ context.Context, _ string, val nebula.Value, _ nebula.InletState, _ nebula.Emitter) error {
	if n.prefix != "" {
		_, err := fmt.Fprintf(n.host.Output(), "%s: %s\n", n.prefix, val.Summary())
		return err
	}
	_, err := fmt.Fprintln(n.host.Output(), val.Summary())
	return err
}

func (n *logSurfaceNode) Close() error { return nil }
