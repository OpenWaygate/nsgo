package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"time"
)

const maxDevReloadHistory = 64

// devReloadTrigger captures when a reload cycle was initiated and when
// file-write settling completed.
type devReloadTrigger struct {
	kind       string    // "initial", "file", or "manual"
	detectedAt time.Time // when the edit or reload request was first noticed
	settledAt  time.Time // when debounce/settle finished and build began
}

// devStateCounts breaks down keys currently held in the dev server's /_nsgo/state
// store by category (window snapshots, navigation stacks, and user DevKeep keys).
type devStateCounts struct {
	Total  int `json:"total"`
	Window int `json:"window"`
	Nav    int `json:"nav"`
	Kept   int `json:"kept"`
}

// devReloadMetrics records structured phase timings and state-preservation counts
// for one nsgo dev build/reload cycle.
type devReloadMetrics struct {
	Cycle           int       `json:"cycle"`
	Trigger         string    `json:"trigger"`
	Target          string    `json:"target"`
	BuildMode       string    `json:"buildMode"`
	GraphReused     bool      `json:"graphReused,omitzero"`
	Overlap         bool      `json:"overlap,omitzero"`
	Outcome         string    `json:"outcome"`
	DetectMs        int64     `json:"detectMs"`
	BuildMs         int64     `json:"buildMs"`
	HandoffMs       int64     `json:"handoffMs"`
	StartMs         int64     `json:"startMs"`
	ReadyMs         int64     `json:"readyMs"`
	TotalMs         int64     `json:"totalMs"`
	StateKeys       int       `json:"stateKeys"`
	WindowStateKeys int       `json:"windowStateKeys"`
	NavStateKeys    int       `json:"navStateKeys"`
	KeptStateKeys   int       `json:"keptStateKeys"`
	StateRestored   int       `json:"stateRestored"`
	Timestamp       time.Time `json:"timestamp"`
}

// devMetricsSnapshot is returned by the authenticated /_nsgo/metrics endpoint.
type devMetricsSnapshot struct {
	Target          string             `json:"target"`
	HostOS          string             `json:"hostOS"`
	StateKeys       int                `json:"stateKeys"`
	WindowStateKeys int                `json:"windowStateKeys"`
	NavStateKeys    int                `json:"navStateKeys"`
	KeptStateKeys   int                `json:"keptStateKeys"`
	StateReads      int                `json:"stateReads"`
	StateWrites     int                `json:"stateWrites"`
	LastReload      *devReloadMetrics  `json:"lastReload,omitempty"`
	History         []devReloadMetrics `json:"history,omitempty"`
}

func categorizeDevState(state map[string]json.RawMessage) devStateCounts {
	var c devStateCounts
	for k := range state {
		c.Total++
		switch {
		case strings.HasPrefix(k, "nsgo:win:"):
			c.Window++
		case strings.HasPrefix(k, "nsgo:nav:"):
			c.Nav++
		default:
			c.Kept++
		}
	}
	return c
}

func (s *devServer) setTarget(target string) {
	s.mu.Lock()
	s.target = target
	s.mu.Unlock()
}

func (s *devServer) stateCounts() devStateCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return categorizeDevState(s.state)
}

func (s *devServer) stateReadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateReads
}

func (s *devServer) lastRestoredStateCount(sinceRead int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stateReads > sinceRead {
		return s.lastStateRestore
	}
	return 0
}

func (s *devServer) recordReload(m devReloadMetrics) {
	s.mu.Lock()
	if m.Timestamp.IsZero() {
		m.Timestamp = time.Now().UTC()
	}
	cp := m
	s.lastReload = &cp
	s.reloadHistory = append(s.reloadHistory, cp)
	if len(s.reloadHistory) > maxDevReloadHistory {
		s.reloadHistory = s.reloadHistory[len(s.reloadHistory)-maxDevReloadHistory:]
	}
	s.mu.Unlock()
}

func (s *devServer) metricsSnapshot() devMetricsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := categorizeDevState(s.state)
	snap := devMetricsSnapshot{
		Target:          s.target,
		HostOS:          runtime.GOOS,
		StateKeys:       counts.Total,
		WindowStateKeys: counts.Window,
		NavStateKeys:    counts.Nav,
		KeptStateKeys:   counts.Kept,
		StateReads:      s.stateReads,
		StateWrites:     s.stateWrites,
		History:         slices.Clone(s.reloadHistory),
	}
	if s.lastReload != nil {
		cp := *s.lastReload
		snap.LastReload = &cp
	}
	return snap
}

func (s *devServer) serveMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET metrics", http.StatusMethodNotAllowed)
		return
	}
	snap := s.metricsSnapshot()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snap)
}

// formatReloadSummary formats one reload cycle's phase timings and state counts
// as a concise detail line for nsgo dev output.
func formatReloadSummary(m devReloadMetrics) string {
	var b strings.Builder
	fmt.Fprintf(&b, "reload #%d", m.Cycle)
	switch m.Outcome {
	case "rollback":
		fmt.Fprintf(&b, ": rolled back in %s (kept previous run; build %s",
			formatDuration(time.Duration(m.TotalMs)*time.Millisecond),
			formatDuration(time.Duration(m.BuildMs)*time.Millisecond))
		if m.BuildMode != "" {
			fmt.Fprintf(&b, " [%s]", m.BuildMode)
		}
		b.WriteByte(')')
		return b.String()
	case "start-error":
		fmt.Fprintf(&b, ": start failed in %s", formatDuration(time.Duration(m.TotalMs)*time.Millisecond))
		if m.Overlap {
			b.WriteString(" (kept previous run)")
		}
		return b.String()
	}

	label := "edit-to-visible"
	if m.Outcome == "timeout" {
		label = "edit-to-visible (ready timeout)"
	} else if m.Outcome == "started" {
		label = "edit-to-start"
	}
	fmt.Fprintf(&b, ": %s %s (", formatDuration(time.Duration(m.TotalMs)*time.Millisecond), label)
	var phases []string
	if m.DetectMs > 0 {
		phases = append(phases, "detect "+formatDuration(time.Duration(m.DetectMs)*time.Millisecond))
	}
	buildPart := "build " + formatDuration(time.Duration(m.BuildMs)*time.Millisecond)
	if m.BuildMode != "" && m.BuildMode != "full" {
		buildPart += " [" + m.BuildMode + "]"
	}
	phases = append(phases, buildPart)
	if m.HandoffMs > 0 {
		phases = append(phases, "handoff "+formatDuration(time.Duration(m.HandoffMs)*time.Millisecond))
	}
	if m.StartMs > 0 {
		phases = append(phases, "start "+formatDuration(time.Duration(m.StartMs)*time.Millisecond))
	}
	if m.Overlap && (m.ReadyMs > 0 || m.Outcome == "ready" || m.Outcome == "timeout") {
		phases = append(phases, "ready "+formatDuration(time.Duration(m.ReadyMs)*time.Millisecond))
	}
	b.WriteString(strings.Join(phases, ", "))
	b.WriteByte(')')

	if m.StateKeys > 0 {
		var parts []string
		if m.WindowStateKeys > 0 {
			parts = append(parts, fmt.Sprintf("%d window", m.WindowStateKeys))
		}
		if m.NavStateKeys > 0 {
			parts = append(parts, fmt.Sprintf("%d nav", m.NavStateKeys))
		}
		if m.KeptStateKeys > 0 {
			parts = append(parts, fmt.Sprintf("%d kept", m.KeptStateKeys))
		}
		fmt.Fprintf(&b, " · state: %d keys", m.StateKeys)
		if len(parts) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
		}
		if m.StateRestored > 0 {
			fmt.Fprintf(&b, ", restored %d", m.StateRestored)
		}
	}
	return b.String()
}
