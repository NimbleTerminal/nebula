// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

//go:build !js && (!cgo || !nebula_miniaudio)

package nodes

import "sync/atomic"

type noopNativeAudioSink struct {
	muted atomic.Bool
}

func openPlatformAudioSink(_ string) (audioOutputSink, error) {
	return &noopNativeAudioSink{}, nil
}

func (s *noopNativeAudioSink) WriteBlock(_ int, _, _ []float32) error { return nil }
func (s *noopNativeAudioSink) SetMuted(m bool)                        { s.muted.Store(m) }
func (s *noopNativeAudioSink) Backend() string                        { return "offline-purego" }
func (s *noopNativeAudioSink) Close() error                           { return nil }
