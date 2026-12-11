package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type nsgoPerfSample struct {
	mark                string
	phase               string
	fps                 *float64
	frameMeanMs         *float64
	frameP50Ms          *float64
	frameP95Ms          *float64
	frameP99Ms          *float64
	frameMaxMs          *float64
	intervalP50Ms       *float64
	intervalP95Ms       *float64
	intervalP99Ms       *float64
	intervalJitterP95Ms *float64
	droppedPct          *float64
	commitsPerSec       *float64
	appMs               *float64
	coreMs              *float64
	items               *float64
	latencyMeanMs       *float64
	latencyP95Ms        *float64
	engineBusyPct       *float64
	gcCyclesSec         *float64
	gcPauseP95Ms        *float64
	gcPauseP99Ms        *float64
	textRTTMeanMs       *float64
	textRTTP95Ms        *float64
	cpuPct              *float64
	gpuPct              *float64
	memoryMB            *float64
}

// ingestNSGoFPSLog parses `nsgo test -fps` output containing `perf mark` and
// `perf fps ...` lines into a normalized Report. If markFilter is non-empty,
// only samples whose active mark equals markFilter or starts with
// markFilter+":" are included.
func ingestNSGoFPSLog(data []byte, profile, workload, markFilter string, refreshHz float64) (*Report, error) {
	if refreshHz <= 0 {
		refreshHz = 60
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var currentMark string
	var samples []nsgoPerfSample
	var unparsedLines int

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if idx := strings.Index(line, "nsgo: perf "); idx >= 0 {
			line = line[idx+len("nsgo: "):]
		} else if idx := strings.Index(line, "perf "); idx >= 0 && (idx == 0 || line[idx-1] == ' ' || line[idx-1] == '\t') {
			line = line[idx:]
		} else {
			continue
		}

		if rest, ok := strings.CutPrefix(line, "perf mark "); ok {
			name := strings.TrimSpace(rest)
			if name == "-" {
				currentMark = ""
			} else if !strings.HasPrefix(name, "frame clock ") {
				currentMark = name
			}
			continue
		}

		if rest, ok := strings.CutPrefix(line, "perf fps "); ok {
			if !matchesMark(currentMark, markFilter) {
				continue
			}
			s, err := parseNSGoPerfLine("fps " + rest)
			if err != nil {
				unparsedLines++
				continue
			}
			s.mark = currentMark
			if phase, ok := strings.CutPrefix(currentMark, markFilter+":"); markFilter != "" && ok {
				s.phase = phase
			} else if _, phase, ok := strings.Cut(currentMark, ":"); ok {
				s.phase = phase
			}
			samples = append(samples, s)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan nsgo-fps log: %w", err)
	}
	if len(samples) == 0 {
		if unparsedLines > 0 {
			if markFilter != "" {
				return nil, fmt.Errorf("no valid nsgo perf samples matched mark %q (%d unparsable perf fps line(s))", markFilter, unparsedLines)
			}
			return nil, fmt.Errorf("no valid nsgo perf samples found in input (%d unparsable perf fps line(s))", unparsedLines)
		}
		if markFilter != "" {
			return nil, fmt.Errorf("no nsgo perf samples matched mark %q", markFilter)
		}
		return nil, errors.New("no nsgo perf samples found in input")
	}

	notes := []string{
		"nsgo-fps percentiles are window-derived (120-frame snapshots); p95, p99 and jitter_p95 use worst-window max across snapshots",
	}
	if unparsedLines > 0 {
		notes = append(notes, fmt.Sprintf("skipped %d unparsable perf fps line(s)", unparsedLines))
	}

	rep := &Report{
		Schema:        reportSchemaVersion,
		Profile:       profile,
		Workload:      workload,
		RefreshHz:     refreshHz,
		SourceFormat:  "nsgo-fps",
		SampleCount:   len(samples),
		WindowDerived: true,
		UnparsedLines: unparsedLines,
		Metrics:       aggregateNSGoSamples(samples),
		Notes:         notes,
	}

	phaseBuckets := map[string][]nsgoPerfSample{}
	for _, s := range samples {
		if s.phase != "" {
			phaseBuckets[s.phase] = append(phaseBuckets[s.phase], s)
		}
	}
	if len(phaseBuckets) > 0 {
		rep.Phases = make(map[string]ReportMetrics, len(phaseBuckets))
		for phase, bucket := range phaseBuckets {
			rep.Phases[phase] = aggregateNSGoSamples(bucket)
		}
	}
	return rep, nil
}

func matchesMark(current, filter string) bool {
	if filter == "" {
		return true
	}
	return current == filter || strings.HasPrefix(current, filter+":")
}

func parseNSGoPerfLine(line string) (nsgoPerfSample, error) {
	fields := strings.Fields(line)
	var s nsgoPerfSample
	if len(fields) < 10 || fields[0] != "fps" {
		return s, errors.New("not a perf snapshot line")
	}
	fps, err := strconv.ParseFloat(fields[1], 64)
	if err != nil {
		return s, err
	}
	s.fps = ptr(fps)

	for i := 2; i < len(fields); i++ {
		switch fields[i] {
		case "frame":
			if i+1 < len(fields) {
				if v, ok := parseMsToken(fields[i+1]); ok {
					s.frameMeanMs = ptr(v)
					i++
				}
			}
		frameLoop:
			for i+2 < len(fields) {
				key, val := fields[i+1], fields[i+2]
				v, ok := parseMsToken(val)
				if !ok {
					break
				}
				switch key {
				case "p50":
					s.frameP50Ms = ptr(v)
				case "p95":
					s.frameP95Ms = ptr(v)
				case "p99":
					s.frameP99Ms = ptr(v)
				case "max":
					s.frameMaxMs = ptr(v)
				default:
					break frameLoop
				}
				i += 2
			}
		case "interval":
		intervalLoop:
			for i+2 < len(fields) {
				key, val := fields[i+1], fields[i+2]
				v, ok := parseMsToken(val)
				if !ok {
					break
				}
				switch key {
				case "p50":
					s.intervalP50Ms = ptr(v)
				case "p95":
					s.intervalP95Ms = ptr(v)
				case "p99":
					s.intervalP99Ms = ptr(v)
				default:
					break intervalLoop
				}
				i += 2
			}
		case "jitter":
			if i+2 < len(fields) && fields[i+1] == "p95" {
				if v, ok := parseMsToken(fields[i+2]); ok {
					s.intervalJitterP95Ms = ptr(v)
					i += 2
				}
			}
		case "dropped":
			if i+1 < len(fields) {
				if v, ok := parsePctToken(fields[i+1]); ok {
					s.droppedPct = ptr(v)
					i++
				}
			}
		case "commits":
			if i+1 < len(fields) {
				if v, ok := parseRateToken(fields[i+1]); ok {
					s.commitsPerSec = ptr(v)
					i++
				}
			}
		case "app":
			if i+1 < len(fields) {
				if v, ok := parseMsToken(fields[i+1]); ok {
					s.appMs = ptr(v)
					i++
				}
			}
		case "core":
			if i+1 < len(fields) {
				if v, ok := parseMsToken(fields[i+1]); ok {
					s.coreMs = ptr(v)
					i++
				}
			}
		case "items":
			if i+1 < len(fields) {
				if v, err := strconv.ParseFloat(fields[i+1], 64); err == nil {
					s.items = ptr(v)
					i++
				}
			}
		case "latency":
			if i+1 < len(fields) {
				if v, ok := parseMsToken(fields[i+1]); ok {
					s.latencyMeanMs = ptr(v)
					i++
				}
			}
			if i+2 < len(fields) && fields[i+1] == "p95" {
				if v, ok := parseMsToken(fields[i+2]); ok {
					s.latencyP95Ms = ptr(v)
					i += 2
				}
			}
		case "engine":
			if i+1 < len(fields) {
				if v, ok := parsePctToken(fields[i+1]); ok {
					s.engineBusyPct = ptr(v)
					i++
				}
			}
		case "gc":
			if i+1 < len(fields) {
				if v, ok := parseRateToken(fields[i+1]); ok {
					s.gcCyclesSec = ptr(v)
					i++
				}
			}
		case "pause":
		pauseLoop:
			for i+2 < len(fields) {
				key, val := fields[i+1], fields[i+2]
				v, ok := parseMsToken(val)
				if !ok {
					break
				}
				switch key {
				case "p95":
					s.gcPauseP95Ms = ptr(v)
				case "p99":
					s.gcPauseP99Ms = ptr(v)
				default:
					break pauseLoop
				}
				i += 2
			}
		case "text":
			if i+3 < len(fields) && fields[i+1] == "round" && fields[i+2] == "trip" {
				if v, ok := parseMsToken(fields[i+3]); ok {
					s.textRTTMeanMs = ptr(v)
					i += 3
				}
				if i+2 < len(fields) && fields[i+1] == "p95" {
					if v, ok := parseMsToken(fields[i+2]); ok {
						s.textRTTP95Ms = ptr(v)
						i += 2
					}
				}
			}
		case "cpu":
			if i+1 < len(fields) {
				if v, ok := parsePctToken(fields[i+1]); ok {
					s.cpuPct = ptr(v)
					i++
				}
			}
		case "gpu":
			if i+1 < len(fields) {
				if v, ok := parsePctToken(fields[i+1]); ok {
					s.gpuPct = ptr(v)
					i++
				}
			}
		case "memory":
			if i+1 < len(fields) {
				if v, ok := parseMBToken(fields[i+1]); ok {
					s.memoryMB = ptr(v)
					i++
				}
			}
		}
	}

	if s.frameMeanMs == nil && s.frameP50Ms == nil && s.frameP95Ms == nil && s.frameP99Ms == nil && s.frameMaxMs == nil {
		return s, errors.New("perf snapshot line missing frame timings")
	}
	return s, nil
}

func aggregateNSGoSamples(samples []nsgoPerfSample) ReportMetrics {
	var (
		fpsList      []float64
		frameMeans   []float64
		frameP50s    []float64
		frameP95s    []float64
		frameP99s    []float64
		frameMaxs    []float64
		ivP50s       []float64
		ivP95s       []float64
		ivP99s       []float64
		ivJitterP95s []float64
		droppeds     []float64
		commits      []float64
		items        []float64
		engineMs     []float64
		ipcMs        []float64
		engineBusy   []float64
		cpus         []float64
		gpus         []float64
		rssMBs       []float64
		gcCycles     []float64
		gcPauseP95s  []float64
		gcPauseP99s  []float64
	)

	for _, s := range samples {
		appendOpt(&fpsList, s.fps)
		appendOpt(&frameMeans, s.frameMeanMs)
		appendOpt(&frameP50s, s.frameP50Ms)
		appendOpt(&frameP95s, s.frameP95Ms)
		appendOpt(&frameP99s, s.frameP99Ms)
		appendOpt(&frameMaxs, s.frameMaxMs)

		hasPositiveInterval := false
		if s.intervalP50Ms != nil && *s.intervalP50Ms > 0 {
			ivP50s = append(ivP50s, *s.intervalP50Ms)
			hasPositiveInterval = true
		}
		if s.intervalP95Ms != nil && *s.intervalP95Ms > 0 {
			ivP95s = append(ivP95s, *s.intervalP95Ms)
			hasPositiveInterval = true
		}
		if s.intervalP99Ms != nil && *s.intervalP99Ms > 0 {
			ivP99s = append(ivP99s, *s.intervalP99Ms)
			hasPositiveInterval = true
		}
		if s.intervalJitterP95Ms != nil && hasPositiveInterval {
			ivJitterP95s = append(ivJitterP95s, *s.intervalJitterP95Ms)
		}

		appendOpt(&droppeds, s.droppedPct)
		appendOpt(&commits, s.commitsPerSec)
		appendOpt(&items, s.items)
		if s.appMs != nil && s.coreMs != nil {
			engineMs = append(engineMs, *s.appMs+*s.coreMs)
		}
		if s.latencyMeanMs != nil {
			ipc := *s.latencyMeanMs
			if s.textRTTMeanMs != nil {
				ipc += *s.textRTTMeanMs
			}
			ipcMs = append(ipcMs, ipc)
		}
		appendOpt(&engineBusy, s.engineBusyPct)
		appendOpt(&cpus, s.cpuPct)
		appendOpt(&gpus, s.gpuPct)
		appendOpt(&rssMBs, s.memoryMB)
		appendOpt(&gcCycles, s.gcCyclesSec)
		appendOpt(&gcPauseP95s, s.gcPauseP95Ms)
		appendOpt(&gcPauseP99s, s.gcPauseP99Ms)
	}

	m := ReportMetrics{
		FrameCount: len(samples),
		FPS:        medianOf(fpsList),
		FrameTimeMs: PercentileMetrics{
			Mean: meanOf(frameMeans),
			P50:  medianOf(frameP50s),
			P95:  maxOf(frameP95s),
			P99:  maxOf(frameP99s),
			Max:  maxOf(frameMaxs),
		},
		FrameIntervalMs: IntervalMetrics{
			P50:       medianOf(ivP50s),
			P95:       maxOf(ivP95s),
			P99:       maxOf(ivP99s),
			JitterP95: maxOf(ivJitterP95s),
		},
		DroppedFramesPct: meanOf(droppeds),
		CPUPct: SubsystemCPUMetrics{
			Total:  medianOf(cpus),
			Engine: medianOf(engineBusy),
			GPU:    medianOf(gpus),
		},
		StageTimeMs: SubsystemStageMs{
			Engine: medianOf(engineMs),
			IPC:    medianOf(ipcMs),
		},
		RSSMB: maxOf(rssMBs),
		GC: GCMetrics{
			PauseP95Ms:   maxOf(gcPauseP95s),
			PauseP99Ms:   maxOf(gcPauseP99s),
			CyclesPerSec: meanOf(gcCycles),
		},
		Commit: CommitMetrics{
			PerSec:    meanOf(commits),
			ItemsMean: meanOf(items),
			ItemsP95:  computePercentiles(items).P95,
		},
	}

	return m
}

func parseMsToken(tok string) (float64, bool) {
	num, ok := strings.CutSuffix(tok, "ms")
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(num, 64)
	return v, err == nil
}

func parsePctToken(tok string) (float64, bool) {
	num, ok := strings.CutSuffix(tok, "%")
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(num, 64)
	return v, err == nil
}

func parseRateToken(tok string) (float64, bool) {
	num, ok := strings.CutSuffix(tok, "/s")
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(num, 64)
	return v, err == nil
}

func parseMBToken(tok string) (float64, bool) {
	num, ok := strings.CutSuffix(tok, "MB")
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(num, 64)
	return v, err == nil
}
