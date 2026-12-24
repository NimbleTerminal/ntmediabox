// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"encoding/binary"
	"io"
	"time"
)

// Kinds of media a session can carry (Client.Handshake).
const (
	KindVideo = "video"
	KindAV    = "av" // pictures as in KindVideo, and the timed sound of streams
)

// Bounds of a stream's sound. Samples are signed 16-bit and interleaved.
const (
	AudioSampleRate     = 48000
	MaxAudioChannels    = 2
	MaxAudioChunkFrames = 4096
	AudioHeaderBytes    = 8 + 8 + 8 + 4 + 1 // gen + seq + time + frames + flags before a chunk's samples
)

const (
	audioHeader       = AudioHeaderBytes
	audioStateHeader  = 8 + 4 + 1 + 4 // gen + rate + channels + largest chunk before the reason
	maxAudioStateLen  = 1 + audioStateHeader + 2 + maxErrLen
	audioFlagDisjoint = 1 << 0
)

// AudioState says what sound a stream has. Channels 0: none, or none any more.
type AudioState struct {
	Gen                       uint64
	Rate, Channels, MaxFrames int
	Reason                    string // of Channels 0; empty when the stream simply has none
}

// AudioChunk is a piece of a stream's sound.
type AudioChunk struct {
	Gen, Seq      uint64
	PTS           time.Duration // when its first frame is due, on the clock of Status.Position
	Discontinuity bool
	Channels      int
	Samples       []int16 // interleaved; only valid until the callback returns
}

// clientAudio is what a Client knows about the current stream's sound. It
// belongs to the reader goroutine.
type clientAudio struct {
	gen       uint64 // the stream that the rest is about
	seq       uint64
	channels  int
	maxFrames int
	announced bool
	ended     bool
	raw       []byte
	samples   []int16
}

// streamKnown reports whether gen is that of a stream this client opened, and
// whether it is still the current one.
func (c *Client) streamKnown(gen uint64) (current, known bool) {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.streamKnownLocked(gen)
}

// audioCurrent is streamKnown for a sound message. Sound of a stream that has
// been replaced was already on its way, and is dropped.
func (c *Client) audioCurrent(gen uint64) (current, known bool) {
	current, known = c.streamKnown(gen)
	if current && c.audio.gen != gen {
		c.audio = clientAudio{gen: gen, raw: c.audio.raw, samples: c.audio.samples}
	}
	return current, known
}

// readAudioState reads a sound state of n bytes, the type byte included.
func (c *Client) readAudioState(n uint32) error {
	if n < 1+audioStateHeader+2 || n > maxAudioStateLen {
		return ErrProtocol
	}
	body := make([]byte, n-1)
	if _, err := io.ReadFull(c.conn, body); err != nil {
		return err
	}
	st, ok := parseAudioState(body)
	if !ok {
		return ErrProtocol
	}
	current, known := c.audioCurrent(st.Gen)
	if !known {
		return ErrProtocol
	}
	if !current {
		return nil
	}
	a := &c.audio
	if a.ended || a.announced && st.Channels != 0 {
		return ErrProtocol
	}
	a.announced, a.ended = true, st.Channels == 0
	a.channels, a.maxFrames = st.Channels, st.MaxFrames
	if c.onAudioState != nil {
		c.onAudioState(st)
	}
	return nil
}

// readAudio reads a chunk of n bytes, the type byte included.
func (c *Client) readAudio(n uint32) error {
	if n < 1+audioHeader || n > 1+audioHeader+MaxAudioChunkFrames*MaxAudioChannels*2 {
		return ErrProtocol
	}
	var h [audioHeader]byte
	if _, err := io.ReadFull(c.conn, h[:]); err != nil {
		return err
	}
	ch := AudioChunk{
		Gen:           binary.BigEndian.Uint64(h[0:8]),
		Seq:           binary.BigEndian.Uint64(h[8:16]),
		PTS:           time.Duration(binary.BigEndian.Uint64(h[16:24])),
		Discontinuity: h[28]&audioFlagDisjoint != 0,
	}
	frames, size := binary.BigEndian.Uint32(h[24:28]), n-1-audioHeader
	if frames < 1 || frames > MaxAudioChunkFrames || size%(frames*2) != 0 {
		return ErrProtocol
	}
	ch.Channels = int(size / (frames * 2))
	if ch.Channels < 1 || ch.Channels > MaxAudioChannels {
		return ErrProtocol
	}
	current, known := c.audioCurrent(ch.Gen)
	if !known {
		return ErrProtocol
	}
	a := &c.audio
	if current {
		if !a.announced || a.ended || ch.Channels != a.channels || int(frames) > a.maxFrames || ch.Seq <= a.seq {
			return ErrProtocol
		}
		a.seq = ch.Seq
	}
	// Everything about the length has been checked by now.
	if cap(a.raw) < int(size) {
		a.raw = make([]byte, size)
	}
	raw := a.raw[:size]
	if _, err := io.ReadFull(c.conn, raw); err != nil {
		return err
	}
	if !current || ch.PTS < 0 || c.onAudio == nil {
		return nil
	}
	a.samples = a.samples[:0]
	for i := 0; i < len(raw); i += 2 {
		a.samples = append(a.samples, int16(binary.BigEndian.Uint16(raw[i:])))
	}
	ch.Samples = a.samples
	c.onAudio(ch)
	return nil
}

func parseAudioState(b []byte) (AudioState, bool) {
	if len(b) < audioStateHeader {
		return AudioState{}, false
	}
	rate, channels, frames := binary.BigEndian.Uint32(b[8:12]), b[12], binary.BigEndian.Uint32(b[13:17])
	reason, rest, ok := readCleanStr(b[audioStateHeader:], maxErrLen, false)
	if !ok || len(rest) != 0 {
		return AudioState{}, false
	}
	silent := channels == 0
	if silent && (rate != 0 || frames != 0) {
		return AudioState{}, false
	}
	if !silent && (rate != AudioSampleRate || channels > MaxAudioChannels || frames < 1 || frames > MaxAudioChunkFrames || len(b) != audioStateHeader+2) {
		return AudioState{}, false
	}
	if reason == "" && len(b) > audioStateHeader+2 {
		reason = unprintableWorkerErr
	}
	return AudioState{
		Gen:       binary.BigEndian.Uint64(b[:8]),
		Rate:      int(rate),
		Channels:  int(channels),
		MaxFrames: int(frames),
		Reason:    reason,
	}, true
}
