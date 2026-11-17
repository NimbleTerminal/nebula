// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nodes

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

// HTTPSourceID is the node type identifier for the capability-scoped HTTP poller.
var HTTPSourceID = nodegraph.MustParseTypeID("source/http@1")

// HTTPSourceDescriptor returns the NodeDescriptor for source/http@1.
func HTTPSourceDescriptor() nebula.NodeDescriptor {
	return nebula.NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:          HTTPSourceID,
			Description: "Fetches an HTTP(S) URL on a schedule or event trigger using host-granted net:<host> capability.",
			Inlets: []nodegraph.PortDef{
				{Name: "trigger", Type: nodegraph.TypeEvent, Description: "Triggers an immediate HTTP fetch."},
			},
			Outlets: []nodegraph.PortDef{
				{Name: "body", Type: nodegraph.TypeBytes, Description: "HTTP 2xx response body bytes."},
				{Name: "status", Type: nodegraph.TypeNumber, Description: "HTTP status code."},
			},
			Params: []nodegraph.ParamDef{
				{Name: "url", Type: nodegraph.ParamString, Required: true, Description: "Target HTTP(S) URL."},
				{Name: "poll", Type: nodegraph.ParamDuration, Default: "60s", Description: "Polling interval (0s disables periodic polling)."},
				{Name: "once", Type: nodegraph.ParamBool, Default: false, Description: "Fetch once on start and exit."},
			},
			Capabilities: []nodegraph.CapabilityRule{
				{
					Kind:             "net",
					RequireScope:     true,
					HostFromURLParam: "url",
					Description:      "Host network permission covering the target URL hostname.",
				},
			},
			Backends: []string{nebula.BackendName},
		},
		Factory: newHTTPSourceNode,
	}
}

type httpSourceNode struct {
	host   nebula.HostServices
	url    string
	poll   time.Duration
	once   bool
	trigCh chan struct{}
}

func newHTTPSourceNode(init nebula.NodeInit) (nebula.Node, error) {
	rawURL := init.Params.String("url", "")
	if rawURL == "" {
		return nil, fmt.Errorf("%w: missing url", nodegraph.ErrInvalidParam)
	}
	poll, err := init.Params.Duration("poll", 60*time.Second)
	if err != nil || poll < 0 {
		return nil, fmt.Errorf("%w: invalid poll duration", nodegraph.ErrInvalidParam)
	}
	return &httpSourceNode{
		host:   init.Host,
		url:    rawURL,
		poll:   poll,
		once:   init.Params.Bool("once", false),
		trigCh: make(chan struct{}, 1),
	}, nil
}

func (n *httpSourceNode) OnInput(_ context.Context, inlet string, _ nebula.Value, _ nebula.InletState, _ nebula.Emitter) error {
	if inlet == "trigger" {
		select {
		case n.trigCh <- struct{}{}:
		default:
		}
	}
	return nil
}

func (n *httpSourceNode) Run(ctx context.Context, out nebula.Emitter) error {
	if err := n.fetchOnce(ctx, out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n.once {
			return err
		}
		n.host.Logf("http fetch error: %v", err)
	}
	if n.once {
		return nil
	}

	var pollCh <-chan struct{}
	if n.poll > 0 {
		ch := make(chan struct{}, 1)
		pollCh = ch
		go func() {
			for {
				if err := nebula.SleepYield(ctx, n.poll); err != nil {
					return
				}
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-pollCh:
			if err := n.fetchOnce(ctx, out); err != nil && ctx.Err() == nil {
				n.host.Logf("http poll error: %v", err)
			}
		case <-n.trigCh:
			if err := n.fetchOnce(ctx, out); err != nil && ctx.Err() == nil {
				n.host.Logf("http trigger error: %v", err)
			}
		}
	}
}

func (n *httpSourceNode) fetchOnce(ctx context.Context, out nebula.Emitter) error {
	resp, err := n.host.FetchHTTP(ctx, http.MethodGet, n.url)
	if err != nil {
		return err
	}
	statusVal, err := nebula.NumberValue(float64(resp.StatusCode))
	if err == nil {
		if emitErr := out.Emit(ctx, "status", statusVal); emitErr != nil {
			return emitErr
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected HTTP status %d from %s", resp.StatusCode, n.url)
	}
	return out.Emit(ctx, "body", nebula.BytesValue(resp.Body))
}

func (n *httpSourceNode) Close() error { return nil }
