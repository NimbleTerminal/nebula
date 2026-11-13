// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js && !((darwin || linux || windows) && (amd64 || arm64))

package nodes

import "context"

func newMPVVideoStream(_ context.Context, _ string, _, _ int, _ float64) (videoFrameStream, error) {
	return nil, errMPVUnavailable
}
