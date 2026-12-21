// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build js

package nodes

import (
	"context"
	"errors"
)

func (n *MediaProbeSourceNode) probeLocalFile(_ context.Context, _ string) (probedMediaResult, error) {
	return probedMediaResult{}, errors.New("media-probe: local filesystem probing is unavailable in js/wasm; use synth:album, synth:podcast, or synth:ambient")
}
