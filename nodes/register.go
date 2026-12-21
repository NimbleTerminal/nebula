// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package nodes provides Nebula's built-in native Go source, transform, GPU,
// and surface node implementations.
package nodes

import "nimbleterminal.dev/nebula"

// RegisterCore registers Nebula's core native node types into cat.
func RegisterCore(cat *nebula.Catalog) error {
	for _, desc := range []nebula.NodeDescriptor{
		HTTPSourceDescriptor(),
		TimerSourceDescriptor(),
		MetroSourceDescriptor(),
		VideoSourceDescriptor(),
		CameraSourceDescriptor(),
		MediaProbeSourceDescriptor(),
		AudioSourceDescriptor(),
		SubtitleSourceDescriptor(),
		FilterTransformDescriptor(),
		TableTransformDescriptor(),
		AggregateTransformDescriptor(),
		StepSeqDescriptor(),
		ControlLFODescriptor(),
		AudioDelayDescriptor(),
		AudioAnalyzeDescriptor(),
		CueSyncDescriptor(),
		TimelineLFODescriptor(),
		TuiffectsDescriptor(),
		ToggleTransformDescriptor(),
		SpatialLayoutDescriptor(),
		HNTypesetterDescriptor(),
		WASMHNTypesetterDescriptor(),
		GPUComputeDescriptor(),
		GPUShaderDescriptor(),
		GPUFilterDescriptor(),
		GPUScene3DDescriptor(),
		NTHTMLSurfaceDescriptor(),
		NTChartsSurfaceDescriptor(),
		ImageSurfaceDescriptor(),
		VideoSurfaceDescriptor(),
		AudioSurfaceDescriptor(),
		NT3DSurfaceDescriptor(),
		LayoutSurfaceDescriptor(),
		LogSurfaceDescriptor(),
	} {
		if err := cat.Register(desc); err != nil {
			return err
		}
	}
	return nil
}

// DefaultCatalog constructs a new Catalog populated with RegisterCore and
// Nebula's embedded standard component library (RegisterStdlib).
func DefaultCatalog() *nebula.Catalog {
	cat := nebula.NewCatalog()
	if err := RegisterCore(cat); err != nil {
		panic(err)
	}
	if err := RegisterStdlib(cat); err != nil {
		panic(err)
	}
	return cat
}
