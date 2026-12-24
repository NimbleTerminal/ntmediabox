// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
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

// AudioDecoder is an optional interface for a StreamDecoder that also has a
// stream's sound. Serve asks on the goroutine that calls all other methods, in
// KindAV sessions only, 30 times a second and before it asks for Status.
type AudioDecoder interface {
	// AudioState says what sound the current stream has. known is false until
	// that can be told. Channels 0 ends the stream's sound for good, so it is
	// for after the last chunk. Serve sets Gen.
	AudioState() (st AudioState, known bool)

	// AudioChunk returns the next chunk when it is time to send it. It is
	// asked until nothing is due, at most 64 times in one round. Serve sets
	// Gen and Seq, and has finished with Samples before it calls again.
	AudioChunk() (c AudioChunk, due bool)
}

// maxAudioChunksPerRound bounds what Serve sends before it goes on with
// status, pictures and commands.
const maxAudioChunksPerRound = 64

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

func appendAudioState(buf []byte, st AudioState) []byte {
	buf = binary.BigEndian.AppendUint64(buf, st.Gen)
	buf = binary.BigEndian.AppendUint32(buf, uint32(st.Rate))
	buf = append(buf, byte(st.Channels))
	buf = binary.BigEndian.AppendUint32(buf, uint32(st.MaxFrames))
	return appendStr(buf, strings.ToValidUTF8(st.Reason, "?"), maxErrLen)
}

// workerAudio sends a stream's sound for Serve. A mistake of the decoder ends
// that stream's sound with a reason. The host would end the connection for it.
type workerAudio struct {
	d        AudioDecoder // nil when the session or the decoder has no sound
	on       bool         // the current stream may still have sound
	sent     AudioState   // of the current stream; Channels 0 until there is one
	seq      uint64
	stateBuf []byte
	samples  []byte
}

// open begins with a new stream, and stop ends with the current one.
func (a *workerAudio) open(gen uint64) { a.on, a.sent, a.seq = a.d != nil, AudioState{Gen: gen}, 0 }
func (a *workerAudio) stop()           { a.on = false }

func (a *workerAudio) announce(w io.Writer, mw *msgWriter, st AudioState) error {
	st.Gen = a.sent.Gen
	a.sent, a.on = st, st.Channels != 0
	a.stateBuf = appendAudioState(a.stateBuf[:0], st)
	return mw.writeMsg(w, msgAudioState, a.stateBuf)
}

func (a *workerAudio) mistake(w io.Writer, mw *msgWriter, format string, args ...any) error {
	return a.announce(w, mw, AudioState{Reason: "decoder returned " + fmt.Sprintf(format, args...)})
}

// round sends what is due.
func (a *workerAudio) round(w io.Writer, mw *msgWriter) error {
	if !a.on {
		return nil
	}
	if st, known := a.d.AudioState(); known {
		st.Gen = a.sent.Gen
		switch {
		case st.Channels == 0:
			return a.announce(w, mw, AudioState{Reason: st.Reason})
		case st.Rate != AudioSampleRate || st.Channels < 0 || st.Channels > MaxAudioChannels || st.MaxFrames < 1 || st.MaxFrames > MaxAudioChunkFrames:
			return a.mistake(w, mw, "sound at %d Hz in %d channels, up to %d frames at once", st.Rate, st.Channels, st.MaxFrames)
		case a.sent.Channels == 0:
			st.Reason = ""
			if err := a.announce(w, mw, st); err != nil {
				return err
			}
		case st.Channels != a.sent.Channels || st.MaxFrames != a.sent.MaxFrames:
			return a.mistake(w, mw, "another kind of sound for the same stream")
		}
	}
	for range maxAudioChunksPerRound {
		c, due := a.d.AudioChunk()
		if !due {
			return nil
		}
		channels := a.sent.Channels
		if channels == 0 {
			return a.mistake(w, mw, "sound before it said of what kind")
		}
		frames := len(c.Samples) / channels
		if c.Channels != channels || len(c.Samples)%channels != 0 || frames < 1 || frames > a.sent.MaxFrames {
			return a.mistake(w, mw, "%d samples in %d channels", len(c.Samples), c.Channels)
		}
		a.seq++
		var h [audioHeader]byte
		binary.BigEndian.PutUint64(h[0:8], a.sent.Gen)
		binary.BigEndian.PutUint64(h[8:16], a.seq)
		binary.BigEndian.PutUint64(h[16:24], uint64(c.PTS))
		binary.BigEndian.PutUint32(h[24:28], uint32(frames))
		if c.Discontinuity {
			h[28] = audioFlagDisjoint
		}
		a.samples = a.samples[:0]
		for _, s := range c.Samples {
			a.samples = binary.BigEndian.AppendUint16(a.samples, uint16(s))
		}
		if err := mw.writeMsg(w, msgAudio, h[:], a.samples); err != nil {
			return err
		}
	}
	return nil
}
