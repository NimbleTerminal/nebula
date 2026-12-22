// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package nebula

import (
	"context"
	"errors"
	"testing"
	"time"

	nodegraph "nimbleterminal.dev/ntnodegraph"
)

type closeTrackingNode struct {
	closes   int
	closeErr error
}

func (n *closeTrackingNode) Close() error {
	n.closes++
	return n.closeErr
}

func newCloseTestEngine(t *testing.T, node *closeTrackingNode) *Engine {
	t.Helper()
	cat := NewCatalog()
	id := nodegraph.MustParseTypeID("source/close-tracker@1")
	cat.MustRegister(NodeDescriptor{
		TypeDef: nodegraph.TypeDef{
			ID:      id,
			Outlets: []nodegraph.PortDef{{Name: "out", Type: nodegraph.TypeNumber}},
		},
		Factory: func(NodeInit) (Node, error) { return node, nil },
	})
	eng, err := NewEngine(&nodegraph.Spec{
		Version: 1,
		Name:    "close",
		Nodes:   map[string]nodegraph.NodeSpec{"a": {Type: id}},
	}, cat, EngineOptions{})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func TestCloseReleasesNodesOfNeverRunEngine(t *testing.T) {
	wantErr := errors.New("close failed")
	node := &closeTrackingNode{closeErr: wantErr}
	eng := newCloseTestEngine(t, node)

	if err := eng.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close = %v, want %v", err, wantErr)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	if node.closes != 1 {
		t.Fatalf("node closed %d times, want 1", node.closes)
	}
	if err := eng.Run(context.Background()); !errors.Is(err, ErrEngineAlreadyRun) {
		t.Fatalf("Run after Close = %v, want ErrEngineAlreadyRun", err)
	}
}

func TestCloseStopsRunningEngineAndWaits(t *testing.T) {
	node := &closeTrackingNode{}
	eng := newCloseTestEngine(t, node)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()
	if err := eng.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close must not return before Run has released the nodes.
	if node.closes != 1 {
		t.Fatalf("node closed %d times when Close returned, want 1", node.closes)
	}
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("Run ended by timeout rather than Close")
	}
}
