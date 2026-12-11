//go:build linux && !android

package microphone

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"structs"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	paSampleS16LE = 3

	paContextUnconnected = 0
	paContextConnecting  = 1
	paContextAuthorizing = 2
	paContextSettingName = 3
	paContextReady       = 4
	paContextFailed      = 5
	paContextTerminated  = 6

	paStreamUnconnected = 0
	paStreamCreating    = 1
	paStreamReady       = 2
	paStreamFailed      = 3
	paStreamTerminated  = 4

	paContextNoFlags      = 0
	paStreamAdjustLatency = 0x2000

	sndPCMStreamCapture       = 1
	sndPCMFormatS16LE         = 2
	sndPCMAccessRWInterleaved = 3
	sndPCMNonblock            = 0x1
	alsaWaitTimeoutMS         = 50
)

// paSampleSpec matches C's struct pa_sample_spec (12 bytes on 64-bit Linux).
type paSampleSpec struct {
	_        structs.HostLayout
	format   int32
	rate     uint32
	channels uint8
	_        [3]byte
}

// paBufferAttr matches C's struct pa_buffer_attr (20 bytes).
type paBufferAttr struct {
	_         structs.HostLayout
	maxlength uint32
	tlength   uint32
	prebuf    uint32
	minreq    uint32
	fragsize  uint32
}

type pulseOps struct {
	mainloopNew             func() uintptr
	mainloopFree            func(m uintptr)
	mainloopStart           func(m uintptr) int32
	mainloopStop            func(m uintptr)
	mainloopLock            func(m uintptr)
	mainloopUnlock          func(m uintptr)
	mainloopWait            func(m uintptr)
	mainloopSignal          func(m uintptr, waitForAccept int32)
	mainloopGetAPI          func(m uintptr) uintptr
	contextNew              func(api uintptr, name *byte) uintptr
	contextUnref            func(c uintptr)
	contextSetStateCallback func(c, cb, userdata uintptr)
	contextConnect          func(c uintptr, server *byte, flags uint32, api uintptr) int32
	contextDisconnect       func(c uintptr)
	contextGetState         func(c uintptr) int32
	contextErrno            func(c uintptr) int32
	streamNew               func(c uintptr, name *byte, ss *paSampleSpec, channelMap uintptr) uintptr
	streamUnref             func(s uintptr)
	streamSetStateCallback  func(s, cb, userdata uintptr)
	streamSetReadCallback   func(s, cb, userdata uintptr)
	streamConnectRecord     func(s uintptr, dev *byte, attr *paBufferAttr, flags uint32) int32
	streamDisconnect        func(s uintptr) int32
	streamGetState          func(s uintptr) int32
	streamPeek              func(s uintptr, data *unsafe.Pointer, nbytes *uintptr) int32
	streamDrop              func(s uintptr) int32
	notifyCB                uintptr
	readCB                  uintptr
}

var pulseLib struct {
	once sync.Once
	err  error
	ops  pulseOps
}

func loadPulse() error {
	pulseLib.once.Do(func() {
		lib, err := purego.Dlopen("libpulse.so.0", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			pulseLib.err = err
			return
		}
		purego.RegisterLibFunc(&pulseLib.ops.mainloopNew, lib, "pa_threaded_mainloop_new")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopFree, lib, "pa_threaded_mainloop_free")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopStart, lib, "pa_threaded_mainloop_start")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopStop, lib, "pa_threaded_mainloop_stop")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopLock, lib, "pa_threaded_mainloop_lock")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopUnlock, lib, "pa_threaded_mainloop_unlock")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopWait, lib, "pa_threaded_mainloop_wait")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopSignal, lib, "pa_threaded_mainloop_signal")
		purego.RegisterLibFunc(&pulseLib.ops.mainloopGetAPI, lib, "pa_threaded_mainloop_get_api")
		purego.RegisterLibFunc(&pulseLib.ops.contextNew, lib, "pa_context_new")
		purego.RegisterLibFunc(&pulseLib.ops.contextUnref, lib, "pa_context_unref")
		purego.RegisterLibFunc(&pulseLib.ops.contextSetStateCallback, lib, "pa_context_set_state_callback")
		purego.RegisterLibFunc(&pulseLib.ops.contextConnect, lib, "pa_context_connect")
		purego.RegisterLibFunc(&pulseLib.ops.contextDisconnect, lib, "pa_context_disconnect")
		purego.RegisterLibFunc(&pulseLib.ops.contextGetState, lib, "pa_context_get_state")
		purego.RegisterLibFunc(&pulseLib.ops.contextErrno, lib, "pa_context_errno")
		purego.RegisterLibFunc(&pulseLib.ops.streamNew, lib, "pa_stream_new")
		purego.RegisterLibFunc(&pulseLib.ops.streamUnref, lib, "pa_stream_unref")
		purego.RegisterLibFunc(&pulseLib.ops.streamSetStateCallback, lib, "pa_stream_set_state_callback")
		purego.RegisterLibFunc(&pulseLib.ops.streamSetReadCallback, lib, "pa_stream_set_read_callback")
		purego.RegisterLibFunc(&pulseLib.ops.streamConnectRecord, lib, "pa_stream_connect_record")
		purego.RegisterLibFunc(&pulseLib.ops.streamDisconnect, lib, "pa_stream_disconnect")
		purego.RegisterLibFunc(&pulseLib.ops.streamGetState, lib, "pa_stream_get_state")
		purego.RegisterLibFunc(&pulseLib.ops.streamPeek, lib, "pa_stream_peek")
		purego.RegisterLibFunc(&pulseLib.ops.streamDrop, lib, "pa_stream_drop")
		pulseLib.ops.notifyCB = purego.NewCallback(func(_, mainloop uintptr) {
			pulseLib.ops.mainloopSignal(mainloop, 0)
		})
		pulseLib.ops.readCB = purego.NewCallback(func(_, _, mainloop uintptr) {
			pulseLib.ops.mainloopSignal(mainloop, 0)
		})
	})
	return pulseLib.err
}

type alsaOps struct {
	open      func(pcmp *uintptr, name *byte, stream, mode int32) int32
	setParams func(pcm uintptr, format, access int32, channels, rate uint32, softResample int32, latency uint32) int32
	prepare   func(pcm uintptr) int32
	wait      func(pcm uintptr, timeout int32) int32
	readi     func(pcm uintptr, buf unsafe.Pointer, frames uint64) int64
	recover   func(pcm uintptr, errCode, silent int32) int32
	close     func(pcm uintptr) int32
}

var alsaLib struct {
	once sync.Once
	err  error
	ops  alsaOps
}

func loadALSA() error {
	alsaLib.once.Do(func() {
		lib, err := purego.Dlopen("libasound.so.2", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			alsaLib.err = err
			return
		}
		purego.RegisterLibFunc(&alsaLib.ops.open, lib, "snd_pcm_open")
		purego.RegisterLibFunc(&alsaLib.ops.setParams, lib, "snd_pcm_set_params")
		purego.RegisterLibFunc(&alsaLib.ops.prepare, lib, "snd_pcm_prepare")
		purego.RegisterLibFunc(&alsaLib.ops.wait, lib, "snd_pcm_wait")
		purego.RegisterLibFunc(&alsaLib.ops.readi, lib, "snd_pcm_readi")
		purego.RegisterLibFunc(&alsaLib.ops.recover, lib, "snd_pcm_recover")
		purego.RegisterLibFunc(&alsaLib.ops.close, lib, "snd_pcm_close")
	})
	return alsaLib.err
}

// Supported says this target can record (libpulse or ALSA is present).
// While nsgotest's fake microphone is connected, it and Allowed and Authorize
// answer from the fake.
func Supported() bool {
	if reachable() {
		return recorderSupported()
	}
	return loadPulse() == nil || loadALSA() == nil
}

// Allowed says this process may record without asking.
func Allowed() bool {
	if reachable() {
		return recorderAllowed()
	}
	return loadPulse() == nil || loadALSA() == nil
}

// Authorize returns nil when an audio capture library is present on Linux, or
// ErrUnavailable if neither PulseAudio nor ALSA can be loaded.
func Authorize() error {
	if reachable() {
		return recorderAuthorize()
	}
	return authorizeSystem()
}

func authorizeSystem() error {
	if loadPulse() == nil || loadALSA() == nil {
		return nil
	}
	return fmt.Errorf("%w: neither libpulse.so.0 nor libasound.so.2 is available", ErrUnavailable)
}

// CaptureFrom records 16-bit mono PCM at rate hertz from the default input via PulseAudio (or PipeWire's PulseAudio compatibility layer) with an ALSA fallback, passing samples to the callback until the Stream stops or the input stream ends. Linux lists no devices yet, so a device other than "" answers ErrNoDevice.
func CaptureFrom(device string, rate int, samples func([]int16)) (*Stream, error) {
	if rate <= 0 {
		return nil, errors.New("microphone: sample rate must be positive")
	}
	if device != "" && !hasDevice(device) {
		return nil, ErrNoDevice
	}
	if err := authorizeSystem(); err != nil {
		return nil, err
	}
	ended := make(chan struct{})
	end := sync.OnceFunc(func() { close(ended) })
	sess, err := openLinuxCapture(rate, 1, false, samples, func(bool) { end() }, func(error) { end() })
	if err != nil {
		return nil, err
	}
	stop := sync.OnceFunc(func() {
		sess.stop()
		end()
	})
	return &Stream{stop: stop, ended: ended}, nil
}

func openWAVCapture(device string, rate, channels int, onSamples func([]int16), onInterrupt func(bool), onError func(error)) (*captureSession, error) {
	if device != "" && !hasDevice(device) {
		return nil, ErrNoDevice
	}
	return openLinuxCapture(rate, channels, true, onSamples, onInterrupt, onError)
}

func openLinuxCapture(rate, channels int, allowFallback bool, onSamples func([]int16), onInterrupt func(bool), onError func(error)) (*captureSession, error) {
	channelList := []int{max(channels, 1)}
	if allowFallback && channels == 2 {
		channelList = []int{2, 1}
	}
	rateList := []int{rate}
	if rate <= 0 {
		rateList = []int{48000, 44100, 16000}
	} else if allowFallback {
		rateList = []int{rate, 48000, 44100, 16000}
	}

	var lastErr error
	if loadPulse() == nil {
		for _, ch := range channelList {
			for _, r := range rateList {
				if sess, err := openPulseCapture(r, ch, onSamples, onInterrupt, onError); err == nil {
					return sess, nil
				} else {
					lastErr = err
				}
			}
		}
	}
	if loadALSA() == nil {
		for _, ch := range channelList {
			for _, r := range rateList {
				if sess, err := openALSACapture(r, ch, onSamples, onInterrupt, onError); err == nil {
					return sess, nil
				} else {
					lastErr = err
				}
			}
		}
	}
	if lastErr == nil {
		lastErr = ErrUnavailable
	}
	return nil, lastErr
}

func openPulseCapture(rate, channels int, onSamples func([]int16), _ func(bool), onError func(error)) (*captureSession, error) {
	return openPulseCaptureWith(pulseLib.ops, rate, channels, onSamples, onError)
}

func openPulseCaptureWith(ops pulseOps, rate, channels int, onSamples func([]int16), onError func(error)) (*captureSession, error) {
	ml := ops.mainloopNew()
	if ml == 0 {
		return nil, fmt.Errorf("%w: pa_threaded_mainloop_new failed", ErrUnavailable)
	}
	api := ops.mainloopGetAPI(ml)
	if api == 0 {
		ops.mainloopFree(ml)
		return nil, fmt.Errorf("%w: pa_threaded_mainloop_get_api failed", ErrUnavailable)
	}

	appName := []byte("nsgo\x00")
	ctx := ops.contextNew(api, &appName[0])
	runtime.KeepAlive(appName)
	if ctx == 0 {
		ops.mainloopFree(ml)
		return nil, fmt.Errorf("%w: pa_context_new failed", ErrUnavailable)
	}
	ops.contextSetStateCallback(ctx, ops.notifyCB, ml)

	ops.mainloopLock(ml)
	if ops.mainloopStart(ml) < 0 {
		ops.contextSetStateCallback(ctx, 0, 0)
		ops.contextUnref(ctx)
		ops.mainloopUnlock(ml)
		ops.mainloopFree(ml)
		return nil, fmt.Errorf("%w: pa_threaded_mainloop_start failed", ErrUnavailable)
	}

	failLocked := func(stream uintptr, msg string) (*captureSession, error) {
		errCode := ops.contextErrno(ctx)
		if stream != 0 {
			ops.streamSetReadCallback(stream, 0, 0)
			ops.streamSetStateCallback(stream, 0, 0)
			ops.streamDisconnect(stream)
			ops.streamUnref(stream)
		}
		ops.contextSetStateCallback(ctx, 0, 0)
		ops.contextDisconnect(ctx)
		ops.contextUnref(ctx)
		ops.mainloopUnlock(ml)
		ops.mainloopStop(ml)
		ops.mainloopFree(ml)
		return nil, fmt.Errorf("%w: %s (code %d)", ErrUnavailable, msg, errCode)
	}

	if ops.contextConnect(ctx, nil, paContextNoFlags, 0) < 0 {
		return failLocked(0, "pa_context_connect failed")
	}
	for {
		st := ops.contextGetState(ctx)
		if st == paContextReady {
			break
		}
		if st == paContextFailed || st == paContextTerminated {
			return failLocked(0, "pa_context_connect failed")
		}
		ops.mainloopWait(ml)
	}

	ss := paSampleSpec{
		format:   paSampleS16LE,
		rate:     uint32(rate),
		channels: uint8(channels),
	}
	streamName := []byte("microphone\x00")
	stream := ops.streamNew(ctx, &streamName[0], &ss, 0)
	runtime.KeepAlive(streamName)
	runtime.KeepAlive(&ss)
	if stream == 0 {
		return failLocked(0, "pa_stream_new failed")
	}
	ops.streamSetStateCallback(stream, ops.notifyCB, ml)
	ops.streamSetReadCallback(stream, ops.readCB, ml)

	frameBytes := channels * 2
	chunkFrames := max(256, rate/50)
	chunkBytes := chunkFrames * frameBytes
	attr := paBufferAttr{
		maxlength: ^uint32(0),
		tlength:   ^uint32(0),
		prebuf:    ^uint32(0),
		minreq:    ^uint32(0),
		fragsize:  uint32(chunkBytes),
	}
	if ops.streamConnectRecord(stream, nil, &attr, paStreamAdjustLatency) < 0 {
		runtime.KeepAlive(&attr)
		return failLocked(stream, "pa_stream_connect_record failed")
	}
	runtime.KeepAlive(&attr)

	for {
		st := ops.streamGetState(stream)
		if st == paStreamReady {
			break
		}
		if st == paStreamFailed || st == paStreamTerminated {
			return failLocked(stream, "pa_stream_connect_record failed")
		}
		ops.mainloopWait(ml)
	}
	ops.mainloopUnlock(ml)

	var stopped atomic.Bool
	var wakeMu sync.Mutex
	var closed bool
	done := make(chan struct{})

	go func() {
		var loopErr error
		defer func() {
			if loopErr != nil && !stopped.Load() && onError != nil {
				onError(loopErr)
			}
		}()
		defer close(done)
		defer func() {
			ops.mainloopLock(ml)
			ops.streamSetReadCallback(stream, 0, 0)
			ops.streamSetStateCallback(stream, 0, 0)
			ops.streamDisconnect(stream)
			ops.streamUnref(stream)
			ops.contextSetStateCallback(ctx, 0, 0)
			ops.contextDisconnect(ctx)
			ops.contextUnref(ctx)
			ops.mainloopUnlock(ml)

			wakeMu.Lock()
			closed = true
			wakeMu.Unlock()

			ops.mainloopStop(ml)
			ops.mainloopFree(ml)
		}()

		var pending []byte
		ops.mainloopLock(ml)
		locked := true
		defer func() {
			if locked {
				ops.mainloopUnlock(ml)
			}
		}()

		for !stopped.Load() {
			if ops.contextGetState(ctx) != paContextReady || ops.streamGetState(stream) != paStreamReady {
				loopErr = fmt.Errorf("microphone: pulseaudio stream ended (code %d)", ops.contextErrno(ctx))
				return
			}
			var dataPtr unsafe.Pointer
			var nbytes uintptr
			if ops.streamPeek(stream, &dataPtr, &nbytes) < 0 {
				loopErr = fmt.Errorf("microphone: pa_stream_peek failed (code %d)", ops.contextErrno(ctx))
				return
			}
			if nbytes == 0 {
				if stopped.Load() {
					return
				}
				ops.mainloopWait(ml)
				continue
			}
			if dataPtr == nil {
				ops.streamDrop(stream)
				continue
			}
			src := unsafe.Slice((*byte)(dataPtr), int(nbytes))
			pending = append(pending, src...)
			ops.streamDrop(stream)

			usable := len(pending) / frameBytes * frameBytes
			if usable == 0 {
				continue
			}
			out := bytesToInt16(pending[:usable])
			rem := len(pending) - usable
			copy(pending[:rem], pending[usable:])
			pending = pending[:rem]

			ops.mainloopUnlock(ml)
			locked = false
			if !stopped.Load() {
				onSamples(out)
			}
			if stopped.Load() {
				return
			}
			ops.mainloopLock(ml)
			locked = true
		}
	}()

	stop := sync.OnceFunc(func() {
		stopped.Store(true)
		wakeMu.Lock()
		if !closed {
			ops.mainloopLock(ml)
			ops.mainloopSignal(ml, 0)
			ops.mainloopUnlock(ml)
		}
		wakeMu.Unlock()
		<-done
	})
	return &captureSession{rate: rate, channels: channels, stop: stop}, nil
}

func openALSACapture(rate, channels int, onSamples func([]int16), _ func(bool), onError func(error)) (*captureSession, error) {
	return openALSACaptureWith(alsaLib.ops, rate, channels, onSamples, onError)
}

func openALSACaptureWith(ops alsaOps, rate, channels int, onSamples func([]int16), onError func(error)) (*captureSession, error) {
	devName := []byte("default\x00")
	var pcm uintptr
	if rc := ops.open(&pcm, &devName[0], sndPCMStreamCapture, sndPCMNonblock); rc < 0 || pcm == 0 {
		runtime.KeepAlive(devName)
		return nil, fmt.Errorf("%w: snd_pcm_open failed (%d)", ErrUnavailable, rc)
	}
	runtime.KeepAlive(devName)

	if rc := ops.setParams(pcm, sndPCMFormatS16LE, sndPCMAccessRWInterleaved, uint32(channels), uint32(rate), 1, 40000); rc < 0 {
		ops.close(pcm)
		return nil, fmt.Errorf("%w: snd_pcm_set_params failed (%d)", ErrUnavailable, rc)
	}
	if rc := ops.prepare(pcm); rc < 0 {
		ops.close(pcm)
		return nil, fmt.Errorf("%w: snd_pcm_prepare failed (%d)", ErrUnavailable, rc)
	}

	chunkFrames := max(256, rate/50)
	frameBytes := channels * 2
	var stopped atomic.Bool
	done := make(chan struct{})
	go func() {
		var loopErr error
		defer func() {
			if loopErr != nil && !stopped.Load() && onError != nil {
				onError(loopErr)
			}
		}()
		defer close(done)
		defer ops.close(pcm)

		raw := make([]byte, chunkFrames*frameBytes)
		for !stopped.Load() {
			n := ops.readi(pcm, unsafe.Pointer(&raw[0]), uint64(chunkFrames))
			runtime.KeepAlive(raw)
			if n == -int64(syscall.EAGAIN) || n == 0 {
				if stopped.Load() {
					return
				}
				w := ops.wait(pcm, alsaWaitTimeoutMS)
				if stopped.Load() {
					return
				}
				if w < 0 && w != -int32(syscall.EINTR) {
					if ops.recover(pcm, w, 1) < 0 {
						loopErr = fmt.Errorf("microphone: snd_pcm_wait failed (%d)", w)
						return
					}
				}
				continue
			}
			if n < 0 {
				if stopped.Load() {
					return
				}
				if n == -int64(syscall.EINTR) {
					continue
				}
				if ops.recover(pcm, int32(n), 1) < 0 {
					loopErr = fmt.Errorf("microphone: snd_pcm_readi failed (%d)", n)
					return
				}
				continue
			}
			if stopped.Load() {
				return
			}
			out := bytesToInt16(raw[:int(n)*frameBytes])
			onSamples(out)
		}
	}()

	stop := sync.OnceFunc(func() {
		stopped.Store(true)
		<-done
	})
	return &captureSession{rate: rate, channels: channels, stop: stop}, nil
}

func bytesToInt16(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := range n {
		out[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return out
}

// linuxVolumeStats matches the start of struct statvfs on 64-bit Linux ABIs.
type linuxVolumeStats struct {
	blockSize, fragmentSize, blocks, free, available uint64
	_                                                [9]uint64
}

var linuxStatvfs = sync.OnceValue(func() func(string, *linuxVolumeStats) int32 {
	sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "statvfs")
	if err != nil {
		return nil
	}
	var fn func(string, *linuxVolumeStats) int32
	purego.RegisterFunc(&fn, sym)
	return fn
})

func availableDiskSpace(dir string) int64 {
	stat := linuxStatvfs()
	if dir == "" || stat == nil {
		return -1
	}
	var st linuxVolumeStats
	if stat(dir, &st) != 0 {
		return -1
	}
	if st.fragmentSize != 0 && st.available > math.MaxInt64/st.fragmentSize {
		return math.MaxInt64
	}
	return int64(st.available * st.fragmentSize)
}

func isNoSpaceError(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
