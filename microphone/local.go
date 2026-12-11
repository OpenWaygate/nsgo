//go:build darwin || windows || (linux && !android)

package microphone

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

const (
	hasLocalRecorder      = true
	partSuffix            = ".part"
	journalName           = ".earlier"
	diskSpaceReserve      = 8 << 20 // 8 MiB, matching Android's RecordingService.RESERVE
	defaultBufferDuration = 4 * time.Second
)

// sampleChunk is either a slice of captured PCM samples or (when samples == nil)
// a gap marker recording how many samples were dropped because the buffer filled.
type sampleChunk struct {
	samples        []int16
	droppedSamples int64
}

type sampleQueue struct {
	items []sampleChunk
	head  int
}

func (q *sampleQueue) len() int {
	return len(q.items) - q.head
}

func (q *sampleQueue) push(c sampleChunk) {
	q.items = append(q.items, c)
}

func (q *sampleQueue) tail() *sampleChunk {
	return &q.items[len(q.items)-1]
}

func (q *sampleQueue) pop() (sampleChunk, bool) {
	if q.head >= len(q.items) {
		return sampleChunk{}, false
	}
	c := q.items[q.head]
	q.items[q.head] = sampleChunk{}
	q.head++
	if q.head == len(q.items) {
		q.items = q.items[:0]
		q.head = 0
	} else if q.head >= 64 && q.head*2 >= len(q.items) {
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items = q.items[:n]
		q.head = 0
	}
	return c, true
}

func bufferSamples(rate, channels int, d time.Duration) int {
	if rate <= 0 {
		rate = 48000
	}
	if channels < 1 {
		channels = 1
	}
	if d <= 0 {
		d = defaultBufferDuration
	}
	frames := max(int64(rate)*int64(d)/int64(time.Second), 1)
	return int(frames) * channels
}

// captureSession is a live platform PCM input opened for RecordWAV.
type captureSession struct {
	rate     int
	channels int
	stop     func()
	resume   func()
}

type localRecorderHooks struct {
	hasDevice      func(id string) bool
	authorize      func() error
	open           func(device string, rate, channels int, onSamples func([]int16), onInterrupt func(bool), onError func(error)) (*captureSession, error)
	freeSpace      func(dir string) int64
	writeAt        func(f *os.File, b []byte, off int64) (int, error)
	bufferDuration time.Duration
	maxData        uint64
	reserve        int64
}

func defaultLocalHooks() localRecorderHooks {
	return localRecorderHooks{
		hasDevice:      hasDevice,
		authorize:      authorizeSystem,
		open:           openWAVCapture,
		freeSpace:      availableDiskSpace,
		bufferDuration: defaultBufferDuration,
		maxData:        uint64(driver.MaxWAVDataBytes),
		reserve:        diskSpaceReserve,
	}
}

var localRec struct {
	mu     sync.Mutex
	active *localRecording
	hooks  *localRecorderHooks // non-nil only in tests
}

func currentLocalHooks() localRecorderHooks {
	localRec.mu.Lock()
	h := localRec.hooks
	localRec.mu.Unlock()
	if h != nil {
		return *h
	}
	return defaultLocalHooks()
}

type localRecording struct {
	rec    *Recording
	dir    string
	target string
	part   string
	file   *os.File

	rate        int
	channels    int
	frameBytes  int
	levelFrames int64
	pause       bool
	maxData     uint64
	reserve     int64
	freeSpace   func(string) int64
	writeAt     func(f *os.File, b []byte, off int64) (int, error)

	sessMu        sync.Mutex
	sess          *captureSession
	sessStopped   bool
	pendingResume bool

	queueMu       sync.Mutex
	queue         sampleQueue
	queuedSamples int
	maxSamples    int
	queueChannels int
	channelsKnown bool

	readyCh chan struct{}
	stopCh  chan struct{}

	closing         atomic.Bool
	silenced        atomic.Bool
	stopCaptureOnce sync.Once

	reasonMu  sync.Mutex
	hasReason bool
	cause     error

	// Writer-goroutine-owned state.
	dataBytes  uint64
	checked    uint64
	heard      int64
	peak       int
	squares    float64
	pcmBuf     []byte
	silenceBuf []byte
}

func startLocalWAV(name string, o RecordOptions) (*Recording, error) {
	hooks := currentLocalHooks()
	// An unknown input fails before the permission prompt, as CaptureFrom's does.
	if o.Device != "" && !hooks.hasDevice(o.Device) {
		return nil, ErrNoDevice
	}
	if err := hooks.authorize(); err != nil {
		return nil, err
	}

	dir, err := recordingsDir()
	if err != nil {
		return nil, err
	}

	bufDur := hooks.bufferDuration
	if bufDur <= 0 {
		bufDur = defaultBufferDuration
	}
	initRate := o.Rate
	if initRate <= 0 {
		initRate = 48000
	}
	initCh := max(o.Channels, 1)

	lr := &localRecording{
		dir:           dir,
		pause:         o.PauseOnInterruption,
		maxData:       hooks.maxData,
		reserve:       hooks.reserve,
		freeSpace:     hooks.freeSpace,
		writeAt:       hooks.writeAt,
		maxSamples:    bufferSamples(initRate, initCh, bufDur),
		queueChannels: initCh,
		readyCh:       make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
	}

	localRec.mu.Lock()
	if localRec.active != nil {
		localRec.mu.Unlock()
		return nil, ErrBusy
	}
	localRec.active = lr
	localRec.mu.Unlock()

	releaseActive := func() {
		localRec.mu.Lock()
		if localRec.active == lr {
			localRec.active = nil
		}
		localRec.mu.Unlock()
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		releaseActive()
		return nil, fmt.Errorf("microphone: cannot make the recordings directory: %w", err)
	}

	repairPartials(dir)

	target := filepath.Join(dir, name)
	part := filepath.Join(dir, "."+name+partSuffix)
	if _, err := os.Stat(target); err == nil {
		releaseActive()
		return nil, &fs.PathError{Op: "record", Path: target, Err: fs.ErrExist}
	}
	if _, err := os.Stat(part); err == nil {
		releaseActive()
		return nil, &fs.PathError{Op: "record", Path: target, Err: fs.ErrExist}
	}
	if free := hooks.freeSpace(dir); free >= 0 && free < hooks.reserve {
		releaseActive()
		return nil, ErrNoSpace
	}

	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		releaseActive()
		if errors.Is(err, fs.ErrExist) {
			return nil, &fs.PathError{Op: "record", Path: target, Err: fs.ErrExist}
		}
		return nil, fmt.Errorf("microphone: %w", err)
	}

	r := &Recording{
		level:   o.Level,
		started: make(chan struct{}),
		ended:   make(chan struct{}),
	}
	if o.Level != nil {
		r.levels = make(chan struct{}, 1)
	}
	lr.rec = r
	lr.target = target
	lr.part = part
	lr.file = f

	onSamples := func(samples []int16) {
		if lr.closing.Load() || len(samples) == 0 {
			return
		}
		if lr.pause && lr.silenced.Load() {
			return
		}
		lr.enqueueSamples(samples)
	}
	onInterrupt := func(silenced bool) {
		if lr.closing.Load() {
			return
		}
		if !lr.pause {
			if silenced {
				go lr.finish(ErrInterrupted)
			}
			return
		}
		lr.sessMu.Lock()
		if lr.sessStopped || lr.closing.Load() {
			lr.sessMu.Unlock()
			return
		}
		if prev := lr.silenced.Swap(silenced); prev == silenced {
			lr.sessMu.Unlock()
			return
		}
		r.mu.Lock()
		r.interrupted = silenced
		r.mu.Unlock()
		var resumeFn func()
		if silenced {
			lr.pendingResume = false
		} else if lr.sess != nil {
			resumeFn = lr.sess.resume
		} else {
			lr.pendingResume = true
		}
		lr.sessMu.Unlock()
		if resumeFn != nil {
			resumeFn()
		}
	}
	onError := func(err error) {
		if lr.closing.Load() || err == nil {
			return
		}
		go lr.finish(err)
	}

	sess, err := hooks.open(o.Device, o.Rate, max(o.Channels, 1), onSamples, onInterrupt, onError)
	if err != nil {
		f.Close()
		os.Remove(part)
		releaseActive()
		return nil, err
	}
	lr.rate = sess.rate
	lr.channels = sess.channels
	lr.frameBytes = sess.channels * 2
	lr.queueMu.Lock()
	lr.queueChannels = sess.channels
	lr.channelsKnown = true
	lr.maxSamples = bufferSamples(sess.rate, sess.channels, bufDur)
	lr.queueMu.Unlock()
	lr.setSession(sess)

	if o.Level != nil {
		interval := o.LevelInterval
		if interval <= 0 {
			interval = 100 * time.Millisecond
		}
		ms := max(interval.Milliseconds(), minLevelInterval)
		lr.levelFrames = max(int64(1), int64(lr.rate)*ms/1000)
	}

	hdr := driver.WAVHeader(lr.rate, lr.channels, 0)
	if _, err := f.WriteAt(hdr[:], 0); err != nil {
		lr.stopCapture()
		f.Close()
		os.Remove(part)
		releaseActive()
		if isNoSpaceError(err) {
			return nil, ErrNoSpace
		}
		return nil, fmt.Errorf("microphone: %w", err)
	}

	r.file = File{Path: target, Rate: lr.rate, Channels: lr.channels}
	r.stopFn = func() { lr.finish(nil) }
	close(r.started)

	go lr.writeLoop(releaseActive)
	if r.levels != nil {
		go r.deliver()
	}
	return r, nil
}

func (lr *localRecording) setReason(err error) {
	lr.reasonMu.Lock()
	if !lr.hasReason {
		lr.hasReason = true
		lr.cause = err
	}
	lr.reasonMu.Unlock()
}

func (lr *localRecording) reason() error {
	lr.reasonMu.Lock()
	defer lr.reasonMu.Unlock()
	return lr.cause
}

func (lr *localRecording) setSession(sess *captureSession) {
	lr.sessMu.Lock()
	lr.sess = sess
	stopped := lr.sessStopped
	resume := !stopped && lr.pendingResume
	lr.pendingResume = false
	lr.sessMu.Unlock()

	if stopped {
		if sess != nil && sess.stop != nil {
			sess.stop()
		}
		return
	}
	if resume && sess != nil && sess.resume != nil {
		sess.resume()
	}
}

func (lr *localRecording) stopCapture() {
	lr.stopCaptureOnce.Do(func() {
		lr.closing.Store(true)
		lr.sessMu.Lock()
		lr.sessStopped = true
		lr.pendingResume = false
		sess := lr.sess
		lr.sessMu.Unlock()
		if sess != nil && sess.stop != nil {
			sess.stop()
		}
		close(lr.stopCh)
	})
}

func (lr *localRecording) finish(cause error) {
	lr.setReason(cause)
	lr.stopCapture()
}

func (lr *localRecording) enqueueSamples(samples []int16) {
	lr.queueMu.Lock()
	if lr.closing.Load() {
		lr.queueMu.Unlock()
		return
	}
	align := 1
	if lr.channelsKnown && lr.queueChannels > 1 {
		align = lr.queueChannels
	}
	usable := len(samples) / align * align
	if usable == 0 {
		lr.queueMu.Unlock()
		return
	}
	samples = samples[:usable]
	space := lr.maxSamples - lr.queuedSamples
	if space > 0 {
		space = space / align * align
	}
	if space >= len(samples) {
		lr.queue.push(sampleChunk{samples: samples})
		lr.queuedSamples += len(samples)
	} else {
		if space > 0 {
			kept := samples[:space]
			lr.queue.push(sampleChunk{samples: kept})
			lr.queuedSamples += len(kept)
		}
		dropped := int64(len(samples) - max(space, 0))
		if lr.queue.len() > 0 && lr.queue.tail().samples == nil {
			lr.queue.tail().droppedSamples += dropped
		} else {
			lr.queue.push(sampleChunk{droppedSamples: dropped})
		}
	}
	lr.queueMu.Unlock()
	select {
	case lr.readyCh <- struct{}{}:
	default:
	}
}

func (lr *localRecording) popChunk() (sampleChunk, bool) {
	lr.queueMu.Lock()
	defer lr.queueMu.Unlock()
	c, ok := lr.queue.pop()
	if !ok {
		return sampleChunk{}, false
	}
	if c.samples != nil {
		lr.queuedSamples -= len(c.samples)
	}
	return c, true
}

func (lr *localRecording) writeFileAt(b []byte, off int64) (int, error) {
	if lr.writeAt != nil {
		return lr.writeAt(lr.file, b, off)
	}
	return lr.file.WriteAt(b, off)
}

func (lr *localRecording) writeLoop(releaseActive func()) {
	for {
		if lr.closing.Load() && lr.reason() != nil {
			goto finalize
		}
		if c, ok := lr.popChunk(); ok {
			if err := lr.writeChunk(c); err != nil {
				lr.setReason(err)
				goto finalize
			}
			continue
		}
		select {
		case <-lr.readyCh:
		case <-lr.stopCh:
			if lr.reason() == nil {
				for {
					c, ok := lr.popChunk()
					if !ok {
						break
					}
					if err := lr.writeChunk(c); err != nil {
						lr.setReason(err)
						goto finalize
					}
				}
			}
			goto finalize
		}
	}

finalize:
	lr.stopCapture()

	var finalErr error
	hdr := driver.WAVHeader(lr.rate, lr.channels, uint32(lr.dataBytes))
	if _, err := lr.writeFileAt(hdr[:], 0); err != nil {
		finalErr = err
	} else if err := lr.file.Sync(); err != nil {
		finalErr = err
	}
	if err := lr.file.Close(); err != nil && finalErr == nil {
		finalErr = err
	}

	finalPath := lr.part
	if err := os.Rename(lr.part, lr.target); err == nil {
		finalPath = lr.target
	} else if finalErr == nil {
		finalErr = err
	}

	if cause := lr.reason(); cause != nil {
		finalErr = cause
	} else if finalErr != nil && isNoSpaceError(finalErr) {
		finalErr = ErrNoSpace
	}

	frames := int64(lr.dataBytes) / int64(lr.frameBytes)
	lr.rec.mu.Lock()
	lr.rec.file = File{Path: finalPath, Rate: lr.rate, Channels: lr.channels}
	lr.rec.frames = frames
	lr.rec.err = finalErr
	lr.rec.interrupted = false
	lr.rec.mu.Unlock()

	releaseActive()
	close(lr.rec.ended)
}

func (lr *localRecording) writeChunk(c sampleChunk) error {
	if c.samples != nil {
		return lr.writeSamples(c.samples)
	}
	return lr.writeSilence(c.droppedSamples)
}

func (lr *localRecording) writeSamples(samples []int16) error {
	usable := len(samples) / lr.channels * lr.channels
	if usable == 0 {
		return nil
	}
	samples = samples[:usable]
	n := uint64(usable * 2)
	if lr.dataBytes+n > lr.maxData {
		return ErrFull
	}

	if cap(lr.pcmBuf) < int(n) {
		lr.pcmBuf = make([]byte, n)
	}
	b := lr.pcmBuf[:n]
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(s))
	}
	return lr.writePCMData(b, samples, int64(usable/lr.channels))
}

func (lr *localRecording) writeSilence(samples int64) error {
	usable := samples / int64(lr.channels) * int64(lr.channels)
	if usable <= 0 {
		return nil
	}
	remaining := uint64(usable) * 2
	if lr.dataBytes+remaining > lr.maxData {
		return ErrFull
	}
	const maxSilenceChunk = 32 << 10 // 32 KiB
	chunkBytes := max(maxSilenceChunk/lr.frameBytes*lr.frameBytes, lr.frameBytes)
	if len(lr.silenceBuf) < chunkBytes {
		lr.silenceBuf = make([]byte, chunkBytes)
	}
	for remaining > 0 {
		n := min(remaining, uint64(chunkBytes))
		frames := int64(n) / int64(lr.frameBytes)
		if err := lr.writePCMData(lr.silenceBuf[:n], nil, frames); err != nil {
			return err
		}
		lr.rec.mu.Lock()
		lr.rec.droppedFrames += frames
		lr.rec.mu.Unlock()
		remaining -= n
	}
	return nil
}

func (lr *localRecording) writePCMData(b []byte, samples []int16, frames int64) error {
	if _, err := lr.writeFileAt(b, int64(driver.WAVHeaderSize)+int64(lr.dataBytes)); err != nil {
		if isNoSpaceError(err) {
			return ErrNoSpace
		}
		if free := lr.freeSpace(lr.dir); free >= 0 && free < lr.reserve {
			return ErrNoSpace
		}
		return fmt.Errorf("microphone: %w", err)
	}
	lr.dataBytes += uint64(len(b))
	totalFrames := int64(lr.dataBytes) / int64(lr.frameBytes)

	if lr.levelFrames > 0 {
		for _, s := range samples {
			v := int(s)
			if v < 0 {
				v = -v
			}
			lr.peak = max(lr.peak, v)
			lr.squares += float64(s) * float64(s)
		}
		lr.heard += frames
		if lr.heard >= lr.levelFrames {
			lvl := Level{
				Peak: float32(min(1.0, float64(lr.peak)/32768.0)),
				RMS:  float32(math.Sqrt(lr.squares/float64(lr.heard*int64(lr.channels))) / 32768.0),
			}
			lr.heard = 0
			lr.peak = 0
			lr.squares = 0

			lr.rec.mu.Lock()
			lr.rec.frames = max(lr.rec.frames, totalFrames)
			lr.rec.pending = lvl
			lr.rec.mu.Unlock()
			if lr.rec.levels != nil {
				select {
				case lr.rec.levels <- struct{}{}:
				default:
				}
			}
		}
	}

	// Patch header and check disk space roughly once a second.
	if lr.dataBytes-lr.checked >= uint64(lr.rate*lr.frameBytes) {
		lr.checked = lr.dataBytes
		hdr := driver.WAVHeader(lr.rate, lr.channels, uint32(lr.dataBytes))
		if _, err := lr.writeFileAt(hdr[:], 0); err != nil {
			if isNoSpaceError(err) {
				return ErrNoSpace
			}
			return fmt.Errorf("microphone: %w", err)
		}
		if free := lr.freeSpace(lr.dir); free >= 0 && free < lr.reserve {
			return ErrNoSpace
		}
		if lr.levelFrames == 0 {
			lr.rec.mu.Lock()
			lr.rec.frames = max(lr.rec.frames, totalFrames)
			lr.rec.mu.Unlock()
		}
	}
	return nil
}

// journalEntry is one persisted terminal record of an earlier partial recording.
type journalEntry struct {
	Path     string `json:"path"`
	Rate     int    `json:"rate"`
	Channels int    `json:"channels"`
	Frames   int64  `json:"frames"`
	Error    string `json:"error"`
}

func repairPartials(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, partSuffix) || len(name) <= 1+len(partSuffix) {
			continue
		}
		partPath := filepath.Join(dir, name)
		f, err := os.OpenFile(partPath, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		var h [driver.WAVHeaderSize]byte
		n, err := f.ReadAt(h[:], 0)
		rate, ch, _, ok := driver.ParseWAVHeader(h[:n])
		if err != nil || n != driver.WAVHeaderSize || !ok {
			f.Close()
			os.Remove(partPath)
			continue
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			continue
		}
		frame := int64(ch * 2)
		rawData := max(int64(0), info.Size()-driver.WAVHeaderSize)
		data := min(rawData, int64(driver.MaxWAVDataBytes)) / frame * frame
		_ = f.Truncate(driver.WAVHeaderSize + data)
		repaired := driver.WAVHeader(rate, ch, uint32(data))
		_, _ = f.WriteAt(repaired[:], 0)
		_ = f.Sync()
		_ = f.Close()

		targetName := name[1 : len(name)-len(partSuffix)]
		targetPath := filepath.Join(dir, targetName)
		at := partPath
		if _, err := os.Stat(targetPath); errors.Is(err, fs.ErrNotExist) {
			if os.Rename(partPath, targetPath) == nil {
				at = targetPath
			}
		}
		journalPut(dir, journalEntry{
			Path:     at,
			Rate:     rate,
			Channels: ch,
			Frames:   data / frame,
			Error:    "partial",
		})
	}
}

func journalPut(dir string, entry journalEntry) {
	items := readJournal(dir)
	items = slices.DeleteFunc(items, func(e journalEntry) bool { return e.Path == entry.Path })
	items = append(items, entry)
	_ = writeJournal(dir, items)
}

func readJournal(dir string) []journalEntry {
	data, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		return nil
	}
	var items []journalEntry
	if json.Unmarshal(data, &items) != nil {
		return nil
	}
	kept := items[:0]
	dropped := false
	for _, e := range items {
		if _, err := os.Stat(e.Path); err == nil {
			kept = append(kept, e)
		} else {
			dropped = true
		}
	}
	if dropped {
		_ = writeJournal(dir, kept)
	}
	return kept
}

func writeJournal(dir string, items []journalEntry) error {
	path := filepath.Join(dir, journalName)
	if len(items) == 0 {
		err := os.Remove(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	next := path + ".next"
	f, err := os.Create(next)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(next)
		return err
	}
	return os.Rename(next, path)
}

func localEarlier() []*Recording {
	localRec.mu.Lock()
	defer localRec.mu.Unlock()
	dir, err := recordingsDir()
	if err != nil {
		return nil
	}
	items := readJournal(dir)
	if len(items) == 0 {
		return nil
	}
	_ = writeJournal(dir, nil)
	out := make([]*Recording, 0, len(items))
	for _, e := range items {
		r := &Recording{
			started: make(chan struct{}),
			ended:   make(chan struct{}),
			file:    File{Path: e.Path, Rate: e.Rate, Channels: e.Channels},
			frames:  e.Frames,
			err:     reportError(report{Error: e.Error}),
		}
		close(r.started)
		close(r.ended)
		out = append(out, r)
	}
	return out
}

func recordingsDir() (string, error) {
	if dir := driver.RecordingsDir(); dir != "" {
		return dir, nil
	}
	base := defaultAppDataDir()
	if base == "" {
		return "", errors.New("microphone: cannot locate the app's data directory")
	}
	return filepath.Join(base, "default", "recordings"), nil
}

func defaultAppDataDir() string {
	switch runtime.GOOS {
	case "darwin", "ios":
		home, _ := os.UserHomeDir()
		if home == "" {
			home = os.Getenv("HOME")
		}
		if home == "" {
			return ""
		}
		return filepath.Join(home, "Library", "Application Support")
	case "windows":
		if dir := os.Getenv("APPDATA"); dir != "" {
			return dir
		}
		dir, _ := os.UserConfigDir()
		return dir
	default:
		if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
			return dir
		}
		home, _ := os.UserHomeDir()
		if home == "" {
			home = os.Getenv("HOME")
		}
		if home == "" {
			return ""
		}
		return filepath.Join(home, ".local", "share")
	}
}
