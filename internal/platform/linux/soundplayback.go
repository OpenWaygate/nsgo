//go:build linux && !android

package linux

import (
	"slices"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

func setSoundVolume(pad uintptr, volume float32) {
	var value gValue
	gValueInit(&value, gTypeDouble)
	gValueSetDouble(&value, float64(volume))
	gObjectSetProperty(pad, cstr("volume"), &value)
	gValueUnset(&value)
}

func (m *soundMixer) endPlayback(play soundPlayback) {
	if play.playback != 0 && m.ended != nil {
		m.ended(play.id, play.playback)
	}
}

func (m *soundMixer) finishVoice(voice soundVoice) {
	m.remove(voice)
	m.endPlayback(voice.play)
}

func (m *soundMixer) control(id uint32, req *driver.AudioRequest) {
	if req.Playback == 0 {
		return
	}
	for i := range m.pending {
		play := &m.pending[i]
		if play.id == id && play.playback == req.Playback {
			switch req.Command {
			case driver.AudioPlaybackStop:
				m.endPlayback(*play)
				m.pending = slices.Delete(m.pending, i, i+1)
			case driver.AudioPlaybackPause:
				if !play.paused {
					play.paused = true
					play.remainingDelay = max(0, time.Until(play.startAt))
				}
			case driver.AudioPlaybackResume:
				if play.paused {
					play.paused = false
					if play.remainingDelay > 0 {
						play.startAt = time.Now().Add(play.remainingDelay)
					} else {
						play.startAt = time.Time{}
					}
					play.remainingDelay = 0
				}
			default:
				play.volume, play.rate, play.pan = req.Volume, req.Rate, req.Pan
			}
			return
		}
	}
	for i, voice := range m.voices {
		if voice.play.id == id && voice.play.playback == req.Playback {
			switch req.Command {
			case driver.AudioPlaybackStop:
				m.finishVoice(voice)
				m.voices = slices.Delete(m.voices, i, i+1)
			case driver.AudioPlaybackPause:
				m.pauseVoice(i)
			case driver.AudioPlaybackResume:
				m.resumeVoice(i)
			default:
				m.updateVoice(i, req.Volume, req.Rate, req.Pan)
			}
			return
		}
	}
}

func (m *soundMixer) pauseVoice(index int) {
	voice := &m.voices[index]
	if voice.paused {
		return
	}
	now := time.Now()
	if now.Before(voice.started) {
		voice.remainingDelay = voice.started.Sub(now)
	} else {
		voice.remainingDelay = 0
		elapsed := now.Sub(voice.started)
		frames := int(elapsed.Seconds() * float64(voice.play.rate) * soundRate)
		total := len(voice.play.pcm) / soundFrameBytes
		if voice.play.loop {
			if total > 0 {
				voice.play.skip = (voice.play.skip + frames) % total
			}
		} else {
			if frames >= total {
				m.finishVoice(*voice)
				m.voices = slices.Delete(m.voices, index, index+1)
				return
			}
			voice.play.pcm = voice.play.pcm[frames*soundFrameBytes:]
		}
	}
	m.remove(*voice)
	voice.bin, voice.src, voice.pad, voice.appsrc, voice.copies = 0, 0, 0, 0, 0
	voice.paused = true
}

func (m *soundMixer) resumeVoice(index int) {
	voice := &m.voices[index]
	if !voice.paused {
		return
	}
	play := voice.play
	play.paused = false
	if voice.remainingDelay > 0 {
		play.startAt = time.Now().Add(voice.remainingDelay)
	} else {
		play.startAt = time.Time{}
	}
	replacement, ok := m.prepareVoice(play)
	if !ok {
		m.voices = slices.Delete(m.voices, index, index+1)
		m.endPlayback(play)
		return
	}
	m.voices[index] = replacement
}

func (m *soundMixer) updateVoice(index int, volume, rate, pan float32) {
	voice := &m.voices[index]
	if voice.paused {
		voice.play.volume, voice.play.rate, voice.play.pan = volume, rate, pan
		return
	}
	// The mixer applies pad volume to each output block. An upstream
	// volume element would have processed the queued PCM already.
	setSoundVolume(voice.pad, volume)
	rateChanged := voice.play.rate != rate
	panChanged := voice.play.pan != pan
	voice.play.volume = volume
	voice.play.pan = pan
	if !rateChanged && (!panChanged || m.mono) {
		return
	}
	m.reconnectVoice(index, rate)
}

func (m *soundMixer) reconnectVoice(index int, rate float32) {
	voice := &m.voices[index]
	start := time.Now().Add(20 * time.Millisecond)
	if start.Before(voice.started) {
		start = voice.started
	}
	elapsed := max(time.Duration(0), start.Sub(voice.started))
	frames := int(elapsed.Seconds() * float64(voice.play.rate) * soundRate)
	total := len(voice.play.pcm) / soundFrameBytes
	play := voice.play
	if play.loop {
		// A looping voice resumes its copies from where the current one is.
		play.skip = (play.skip + frames) % total
	} else {
		if frames >= total {
			return // the source finished and only the output buffer remains
		}
		play.pcm = play.pcm[frames*soundFrameBytes:]
	}
	play.rate, play.startAt = rate, start
	// The source caps determine speed and audiopanorama determines pan. Reconnect the remaining PCM while preserving this playback's position and eviction order.
	m.remove(*voice)
	replacement, ok := m.prepareVoice(play)
	if !ok {
		m.voices = slices.Delete(m.voices, index, index+1)
		m.endPlayback(play)
		return
	}
	m.voices[index] = replacement
}
