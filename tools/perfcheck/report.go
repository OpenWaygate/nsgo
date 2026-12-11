package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
)

const reportSchemaVersion = 1

// Report is the normalized, reproducible performance measurement report produced
// by ingesting nsgo test -fps logs, Android dumpsys gfxinfo framestats, or
// Android FrameTimeline traces, and checked against perf-budgets.yaml.
type Report struct {
	Schema        int                      `json:"schema"`
	GeneratedAt   string                   `json:"generated_at,omitempty"`
	Profile       string                   `json:"profile"`
	Workload      string                   `json:"workload"`
	RefreshHz     float64                  `json:"refresh_hz"`
	SourceFormat  string                   `json:"source_format,omitempty"`
	Comparator    string                   `json:"comparator,omitempty"`
	Hardware      string                   `json:"hardware,omitempty"`
	Build         string                   `json:"build,omitempty"`
	SampleCount   int                      `json:"sample_count"`
	Partial       bool                     `json:"partial,omitempty"`
	PartialReason string                   `json:"partial_reason,omitempty"`
	WindowDerived bool                     `json:"window_derived,omitempty"`
	UnparsedLines int                      `json:"unparsed_lines,omitempty"`
	Metrics       ReportMetrics            `json:"metrics"`
	Phases        map[string]ReportMetrics `json:"phases,omitempty"`
	Notes         []string                 `json:"notes,omitempty"`
}

// ReportMetrics holds aggregated performance measurements for a workload or phase.
type ReportMetrics struct {
	FrameCount       int                 `json:"frame_count,omitempty"`
	FPS              *float64            `json:"fps,omitempty"`
	FrameTimeMs      PercentileMetrics   `json:"frame_time_ms"`
	FrameIntervalMs  IntervalMetrics     `json:"frame_interval_ms"`
	DroppedFramesPct *float64            `json:"dropped_frames_pct,omitempty"`
	JankPct          *float64            `json:"jank_pct,omitempty"`
	JankFrames       int                 `json:"jank_frames,omitempty"`
	InputToDisplayMs PercentileMetrics   `json:"input_to_display_ms"`
	CPUPct           SubsystemCPUMetrics `json:"cpu_pct"`
	StageTimeMs      SubsystemStageMs    `json:"stage_time_ms"`
	RSSMB            *float64            `json:"rss_mb,omitempty"`
	GC               GCMetrics           `json:"gc"`
	Commit           CommitMetrics       `json:"commit"`
}

// PercentileMetrics holds distribution statistics in milliseconds.
type PercentileMetrics struct {
	Mean *float64 `json:"mean,omitempty"`
	P50  *float64 `json:"p50,omitempty"`
	P95  *float64 `json:"p95,omitempty"`
	P99  *float64 `json:"p99,omitempty"`
	Max  *float64 `json:"max,omitempty"`
}

// IntervalMetrics holds frame interval percentiles and pacing jitter relative to 1000/refresh_hz.
type IntervalMetrics struct {
	Mean      *float64 `json:"mean,omitempty"`
	P50       *float64 `json:"p50,omitempty"`
	P95       *float64 `json:"p95,omitempty"`
	P99       *float64 `json:"p99,omitempty"`
	Max       *float64 `json:"max,omitempty"`
	JitterP95 *float64 `json:"jitter_p95,omitempty"`
	JitterP99 *float64 `json:"jitter_p99,omitempty"`
}

// SubsystemCPUMetrics attributes CPU usage (% of one core) across subsystems.
type SubsystemCPUMetrics struct {
	Total        *float64 `json:"total,omitempty"`
	Engine       *float64 `json:"engine,omitempty"`
	IPC          *float64 `json:"ipc,omitempty"`
	NativeRender *float64 `json:"native_render,omitempty"`
	GPU          *float64 `json:"gpu,omitempty"`
	GoGC         *float64 `json:"go_gc,omitempty"`
}

// SubsystemStageMs attributes per-frame wall time (ms) across subsystems.
type SubsystemStageMs struct {
	Engine       *float64 `json:"engine,omitempty"`
	IPC          *float64 `json:"ipc,omitempty"`
	NativeRender *float64 `json:"native_render,omitempty"`
	GPU          *float64 `json:"gpu,omitempty"`
	GoGC         *float64 `json:"go_gc,omitempty"`
}

// GCMetrics holds Go garbage collector pause percentiles and cycle rate.
type GCMetrics struct {
	PauseP50Ms   *float64 `json:"pause_p50_ms,omitempty"`
	PauseP95Ms   *float64 `json:"pause_p95_ms,omitempty"`
	PauseP99Ms   *float64 `json:"pause_p99_ms,omitempty"`
	CyclesPerSec *float64 `json:"cycles_per_sec,omitempty"`
}

// CommitMetrics holds commit frequency and mount-batch size metrics.
type CommitMetrics struct {
	PerSec    *float64 `json:"per_sec,omitempty"`
	ItemsMean *float64 `json:"items_mean,omitempty"`
	ItemsP95  *float64 `json:"items_p95,omitempty"`
	BytesMean *float64 `json:"bytes_mean,omitempty"`
}

func ptr(v float64) *float64 {
	return new(round3(v))
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

// refreshPeriodMs returns the nominal display frame period in milliseconds.
// At 60 Hz this is 16.6667 ms; at 120 Hz this is 8.3333 ms.
func refreshPeriodMs(refreshHz float64) float64 {
	if refreshHz <= 0 {
		return 1000.0 / 60.0
	}
	return 1000.0 / refreshHz
}

// computePercentiles returns mean, p50, p95, p99, and max using nearest-rank
// percentiles matching internal/engine.statOf.
func computePercentiles(samples []float64) PercentileMetrics {
	if len(samples) == 0 {
		return PercentileMetrics{}
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	var sum float64
	for _, s := range sorted {
		sum += s
	}
	return PercentileMetrics{
		Mean: ptr(sum / float64(len(sorted))),
		P50:  ptr(quantileSorted(sorted, 0.50)),
		P95:  ptr(quantileSorted(sorted, 0.95)),
		P99:  ptr(quantileSorted(sorted, 0.99)),
		Max:  ptr(sorted[len(sorted)-1]),
	}
}

// computeIntervalMetrics computes frame-interval percentiles and absolute
// pacing jitter relative to the nominal display refresh period.
func computeIntervalMetrics(intervalsMs []float64, refreshHz float64) IntervalMetrics {
	if len(intervalsMs) == 0 {
		return IntervalMetrics{}
	}
	p := computePercentiles(intervalsMs)
	nominal := refreshPeriodMs(refreshHz)
	jitters := make([]float64, len(intervalsMs))
	for i, iv := range intervalsMs {
		jitters[i] = math.Abs(iv - nominal)
	}
	slices.Sort(jitters)
	return IntervalMetrics{
		Mean:      p.Mean,
		P50:       p.P50,
		P95:       p.P95,
		P99:       p.P99,
		Max:       p.Max,
		JitterP95: ptr(quantileSorted(jitters, 0.95)),
		JitterP99: ptr(quantileSorted(jitters, 0.99)),
	}
}

func quantileSorted(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := max(int(math.Ceil(float64(len(sorted))*q))-1, 0)
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

func meanOf(samples []float64) *float64 {
	if len(samples) == 0 {
		return nil
	}
	var sum float64
	for _, v := range samples {
		sum += v
	}
	return ptr(sum / float64(len(samples)))
}

func medianOf(samples []float64) *float64 {
	if len(samples) == 0 {
		return nil
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	return ptr(quantileSorted(sorted, 0.50))
}

func maxOf(samples []float64) *float64 {
	if len(samples) == 0 {
		return nil
	}
	m := samples[0]
	for _, v := range samples[1:] {
		m = max(m, v)
	}
	return ptr(m)
}

func parseReportJSON(data []byte) (*Report, error) {
	var r Report
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("parse perf report: %w", err)
	}
	if err := validateReport(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

func readReportJSON(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseReportJSON(data)
}

func writeReportJSON(path string, r *Report) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func validateReport(r *Report) error {
	var errs []error
	if r.Schema != reportSchemaVersion {
		errs = append(errs, fmt.Errorf("report schema is %d, want %d", r.Schema, reportSchemaVersion))
	}
	if strings.TrimSpace(r.Profile) == "" {
		errs = append(errs, errors.New("report profile is required"))
	}
	if strings.TrimSpace(r.Workload) == "" {
		errs = append(errs, errors.New("report workload is required"))
	}
	if !validPositive(r.RefreshHz) {
		errs = append(errs, fmt.Errorf("report refresh_hz must be > 0, got %v", r.RefreshHz))
	}
	return errors.Join(errs...)
}
