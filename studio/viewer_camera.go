// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package studio

import (
	"fmt"
	"math"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"nimbleterminal.dev/nebula"
	nodegraph "nimbleterminal.dev/ntnodegraph"
)

const viewerCameraSettleDelay = 150 * time.Millisecond

type viewerCamSettleMsg struct {
	epoch uint64
}

type viewerOrbitPose struct {
	yaw   float64
	pitch float64
	zoom  float64
	panX  float64
	panY  float64
}

type viewerCameraState struct {
	dragging    bool
	panMode     bool
	lastX       int
	lastY       int
	lastClick   time.Time
	activeNodes []string
	poses       map[string]viewerOrbitPose
	settleEpoch uint64
}

func defaultViewerOrbitPose(ns nodegraph.NodeSpec) viewerOrbitPose {
	pose := viewerOrbitPose{
		yaw:   35.0,
		pitch: 26.0,
		zoom:  1.0,
	}
	if v, ok := paramFloat(ns.Params, "yaw"); ok {
		pose.yaw = v
	} else if v, ok := paramFloat(ns.Params, "azimuth"); ok {
		pose.yaw = v
	}
	if v, ok := paramFloat(ns.Params, "pitch"); ok {
		pose.pitch = math.Max(-87.0, math.Min(87.0, v))
	} else if v, ok := paramFloat(ns.Params, "elevation"); ok {
		pose.pitch = math.Max(-87.0, math.Min(87.0, v))
	}
	if v, ok := paramFloat(ns.Params, "zoom"); ok && v > 0 {
		pose.zoom = math.Max(0.12, math.Min(8.0, v))
	}
	return pose
}

func paramFloat(params map[string]any, key string) (float64, bool) {
	if params == nil {
		return 0, false
	}
	switch x := params[key].(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return x, true
		}
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func paramString(params map[string]any, key, fallback string) string {
	if params == nil {
		return fallback
	}
	if s, ok := params[key].(string); ok && s != "" {
		return s
	}
	return fallback
}

// resolveViewerCameraNodes finds the nearest 3D camera-accepting node(s) feeding
// the Studio right-pane Viewer (either the active tapped node or the rendered
// surface node). Returns nil when viewing a 2D/text pipeline with no camera inlet.
func (m *Model) resolveViewerCameraNodes() []string {
	if m.engine == nil || m.catalog == nil {
		return nil
	}
	spec := m.engine.FlatSpec()
	if spec == nil || len(spec.Nodes) == 0 {
		return nil
	}

	var roots []string
	if tap := m.activeViewerTapNode(); tap != "" {
		if _, ok := spec.Nodes[tap]; ok {
			roots = append(roots, tap)
		}
	}
	if len(roots) == 0 {
		for _, cand := range []string{m.lastRasterNodeID, m.lastSurfaceID, m.lastTTYNodeID} {
			if cand != "" {
				if _, ok := spec.Nodes[cand]; ok && !slices.Contains(roots, cand) {
					roots = append(roots, cand)
				}
			}
		}
	}
	if len(roots) == 0 {
		for _, id := range spec.SortedNodeIDs() {
			ns := spec.Nodes[id]
			if ns.Type.Namespace == nodegraph.NamespaceSurface {
				roots = append(roots, id)
			}
		}
	}
	if len(roots) == 0 {
		return nil
	}

	isCameraSink := func(nodeID string, ns nodegraph.NodeSpec) bool {
		desc, ok := m.catalog.Lookup(ns.Type)
		if !ok {
			return false
		}
		hasCam := false
		for _, in := range desc.TypeDef.Inlets {
			if in.Name == "camera" && in.Type.Base == nodegraph.BaseJSON {
				hasCam = true
				break
			}
		}
		if !hasCam {
			return false
		}
		// surface/nt3d@1 with mesh="quad" (default) and an incoming texture edge
		// (without 3D geometry/scene/trigger edges or wireframe renderer) acts as a
		// fullscreen 2D GPU texture presenter; walk past it so mouse drag/wheel
		// orbits upstream gpu/scene3d@1 (or ignores pure 2D gpu/shader@1 pipelines).
		if ns.Type.Namespace == nodegraph.NamespaceSurface && ns.Type.Name == "nt3d" {
			mesh := paramString(ns.Params, "mesh", "quad")
			renderer := paramString(ns.Params, "renderer", "auto")
			if mesh == "quad" && renderer != "wireframe" {
				hasTexEdge := false
				has3DEdge := false
				for _, edge := range spec.Edges {
					if edge.To.Node != nodeID {
						continue
					}
					switch edge.To.Port {
					case "texture":
						hasTexEdge = true
					case "geometry", "scene", "trigger", "camera":
						has3DEdge = true
					}
				}
				if hasTexEdge && !has3DEdge {
					return false
				}
			}
		}
		return true
	}

	visited := make(map[string]bool, len(spec.Nodes))
	queue := append([]string(nil), roots...)
	for _, r := range roots {
		visited[r] = true
	}

	var targets []string
	for depth := 0; depth < 8 && len(queue) > 0 && len(targets) == 0; depth++ {
		var next []string
		for _, cur := range queue {
			ns, ok := spec.Nodes[cur]
			if !ok {
				continue
			}
			if isCameraSink(cur, ns) {
				targets = append(targets, cur)
				continue
			}
			for _, edge := range spec.Edges {
				if edge.To.Node == cur && !visited[edge.From.Node] {
					visited[edge.From.Node] = true
					next = append(next, edge.From.Node)
				}
			}
		}
		queue = next
	}
	slices.Sort(targets)
	return targets
}

func (m *Model) ensureViewerPose(nodeID string) viewerOrbitPose {
	if m.viewerCam.poses == nil {
		m.viewerCam.poses = make(map[string]viewerOrbitPose)
	}
	if p, ok := m.viewerCam.poses[nodeID]; ok {
		return p
	}
	var ns nodegraph.NodeSpec
	if m.engine != nil {
		if sp := m.engine.FlatSpec(); sp != nil {
			ns = sp.Nodes[nodeID]
		}
	}
	p := defaultViewerOrbitPose(ns)
	m.viewerCam.poses[nodeID] = p
	return p
}

func (m *Model) dispatchViewerCamera(nodes []string, settled bool) {
	if m.engine == nil || len(nodes) == 0 {
		return
	}
	for _, id := range nodes {
		p := m.ensureViewerPose(id)
		yaw, pitch, zoom, px, py := p.yaw, p.pitch, p.zoom, p.panX, p.panY
		st := settled
		val, err := nebula.Camera3DValue(nebula.Camera3DPose{
			Yaw:     &yaw,
			Pitch:   &pitch,
			Zoom:    &zoom,
			PanX:    &px,
			PanY:    &py,
			Settled: &st,
		})
		if err != nil {
			continue
		}
		_ = m.engine.SendInput(m.runCtx, id, "camera", val)
	}
}

func (m *Model) scheduleViewerCamSettle(nodes []string) tea.Cmd {
	m.viewerCam.activeNodes = append([]string(nil), nodes...)
	m.viewerCam.settleEpoch++
	ep := m.viewerCam.settleEpoch
	return tea.Tick(viewerCameraSettleDelay, func(time.Time) tea.Msg {
		return viewerCamSettleMsg{epoch: ep}
	})
}

func (m *Model) handleViewerCamSettle(ev viewerCamSettleMsg) tea.Cmd {
	if ev.epoch != m.viewerCam.settleEpoch || m.viewerCam.dragging {
		return nil
	}
	targets := m.viewerCam.activeNodes
	if len(targets) == 0 {
		targets = m.resolveViewerCameraNodes()
	}
	m.dispatchViewerCamera(targets, true)
	return nil
}

func (m *Model) handleViewerMouseClick(mev tea.Mouse) (bool, tea.Cmd) {
	if m.layout == LayoutGraphFull {
		return false, nil
	}
	solved := m.ShellLayout()
	vwRect, ok := solved.OuterRect(m.shell.viewerID)
	if !ok || !vwRect.Contains(mev.X, mev.Y) {
		return false, nil
	}
	targets := m.resolveViewerCameraNodes()
	if len(targets) == 0 {
		return false, nil
	}

	m.focusRightPane = true
	now := time.Now()
	if mev.Button == tea.MouseLeft && !m.viewerCam.lastClick.IsZero() && now.Sub(m.viewerCam.lastClick) <= 380*time.Millisecond {
		m.viewerCam.lastClick = time.Time{}
		m.viewerCam.dragging = false
		if sp := m.engine.FlatSpec(); sp != nil {
			for _, id := range targets {
				p := defaultViewerOrbitPose(sp.Nodes[id])
				if m.viewerCam.poses == nil {
					m.viewerCam.poses = make(map[string]viewerOrbitPose)
				}
				m.viewerCam.poses[id] = p
			}
		}
		m.dispatchViewerCamera(targets, true)
		m.statusBanner = "Reset 3D camera pose"
		return true, nil
	}
	m.viewerCam.lastClick = now

	switch mev.Button {
	case tea.MouseLeft:
		m.viewerCam.dragging = true
		m.viewerCam.panMode = mev.Mod&tea.ModShift != 0
		m.viewerCam.lastX = mev.X
		m.viewerCam.lastY = mev.Y
		m.viewerCam.activeNodes = targets
		return true, nil
	case tea.MouseRight, tea.MouseMiddle:
		m.viewerCam.dragging = true
		m.viewerCam.panMode = true
		m.viewerCam.lastX = mev.X
		m.viewerCam.lastY = mev.Y
		m.viewerCam.activeNodes = targets
		return true, nil
	default:
		return false, nil
	}
}

func (m *Model) handleViewerMouseMotion(mev tea.Mouse) (bool, tea.Cmd) {
	if !m.viewerCam.dragging {
		return false, nil
	}
	dx := mev.X - m.viewerCam.lastX
	dy := mev.Y - m.viewerCam.lastY
	if dx == 0 && dy == 0 {
		return true, nil
	}
	m.viewerCam.lastX = mev.X
	m.viewerCam.lastY = mev.Y

	targets := m.viewerCam.activeNodes
	if len(targets) == 0 {
		targets = m.resolveViewerCameraNodes()
	}
	if len(targets) == 0 {
		m.viewerCam.dragging = false
		return false, nil
	}

	for _, id := range targets {
		p := m.ensureViewerPose(id)
		if m.viewerCam.panMode {
			step := 0.035 * p.zoom
			p.panX = math.Max(-20.0, math.Min(20.0, p.panX-float64(dx)*step))
			p.panY = math.Max(-20.0, math.Min(20.0, p.panY+float64(dy)*step))
		} else {
			p.yaw += float64(dx) * 3.2
			p.pitch = math.Max(-87.0, math.Min(87.0, p.pitch+float64(dy)*2.4))
		}
		m.viewerCam.poses[id] = p
	}
	m.dispatchViewerCamera(targets, false)
	if len(targets) > 0 {
		p := m.viewerCam.poses[targets[0]]
		m.statusBanner = fmt.Sprintf("3D Camera · yaw %.0f° pitch %.0f° zoom %.2f×", p.yaw, p.pitch, p.zoom)
	}
	return true, nil
}

func (m *Model) handleViewerMouseRelease() (bool, tea.Cmd) {
	if !m.viewerCam.dragging {
		return false, nil
	}
	m.viewerCam.dragging = false
	targets := m.viewerCam.activeNodes
	if len(targets) == 0 {
		targets = m.resolveViewerCameraNodes()
	}
	if len(targets) == 0 {
		return true, nil
	}
	return true, m.scheduleViewerCamSettle(targets)
}

func (m *Model) handleViewerMouseWheel(mev tea.Mouse) (bool, tea.Cmd) {
	if m.layout == LayoutGraphFull {
		return false, nil
	}
	solved := m.ShellLayout()
	vwRect, ok := solved.OuterRect(m.shell.viewerID)
	if !ok || !vwRect.Contains(mev.X, mev.Y) {
		return false, nil
	}
	targets := m.resolveViewerCameraNodes()
	if len(targets) == 0 {
		return false, nil
	}
	var factor float64
	switch mev.Button {
	case tea.MouseWheelUp:
		factor = 0.88
	case tea.MouseWheelDown:
		factor = 1.14
	default:
		return false, nil
	}
	for _, id := range targets {
		p := m.ensureViewerPose(id)
		p.zoom = math.Max(0.12, math.Min(8.0, p.zoom*factor))
		m.viewerCam.poses[id] = p
	}
	m.dispatchViewerCamera(targets, false)
	if len(targets) > 0 {
		p := m.viewerCam.poses[targets[0]]
		m.statusBanner = fmt.Sprintf("3D Camera · yaw %.0f° pitch %.0f° zoom %.2f×", p.yaw, p.pitch, p.zoom)
	}
	return true, m.scheduleViewerCamSettle(targets)
}
