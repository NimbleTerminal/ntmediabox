// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Messages are written by hand here, so that the tests hold the code to the
// layout that is documented and not to itself.

func stateMsg(gen uint64, rate uint32, channels byte, maxFrames uint32, reason string) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(1+8+4+1+4+2+len(reason)))
	b.WriteByte(12)
	_ = binary.Write(&b, binary.BigEndian, gen)
	_ = binary.Write(&b, binary.BigEndian, rate)
	b.WriteByte(channels)
	_ = binary.Write(&b, binary.BigEndian, maxFrames)
	_ = binary.Write(&b, binary.BigEndian, uint16(len(reason)))
	b.WriteString(reason)
	return b.Bytes()
}

func stereo(gen uint64) []byte { return stateMsg(gen, 48000, 2, 4096, "") }

func soundHeader(length uint32, gen, seq uint64, at time.Duration, frames uint32, flags byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, length)
	b.WriteByte(13)
	_ = binary.Write(&b, binary.BigEndian, gen)
	_ = binary.Write(&b, binary.BigEndian, seq)
	_ = binary.Write(&b, binary.BigEndian, int64(at))
	_ = binary.Write(&b, binary.BigEndian, frames)
	b.WriteByte(flags)
	return b.Bytes()
}

// soundMsg is a stereo chunk.
func soundMsg(gen, seq uint64, at time.Duration, samples ...int16) []byte {
	b := bytes.NewBuffer(soundHeader(uint32(1+29+2*len(samples)), gen, seq, at, uint32(len(samples)/2), 0))
	_ = binary.Write(b, binary.BigEndian, samples)
	return b.Bytes()
}

// soundLog keeps what a client's callbacks were given.
type soundLog struct {
	states chan AudioState
	chunks chan AudioChunk
	status chan Status
}

// rawAudioClient is a client in a session of the given kind, with n streams
// opened one after another, and the connection a worker would have.
func rawAudioClient(t testing.TB, kind string, n int) (*Client, net.Conn, *soundLog) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	log := &soundLog{make(chan AudioState, 64), make(chan AudioChunk, 64), make(chan Status, 64)}
	c := NewClientWithOptions(a, ClientOptions{
		OnStatus:     func(s Status) { log.status <- s },
		OnAudioState: func(s AudioState) { log.states <- s },
		OnAudio: func(ch AudioChunk) {
			ch.Samples = slices.Clone(ch.Samples)
			log.chunks <- ch
		},
	})
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()
	if err := c.Handshake(kind); err != nil {
		t.Fatal(err)
	}
	for range n {
		if _, err := c.OpenStream(StreamRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	return c, b, log
}

func hear[T any](t *testing.T, ch chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(patience):
		t.Fatal("nothing arrived")
		panic("unreachable")
	}
}

// settle sends a status and waits for it: everything before it has been read.
func settle(t *testing.T, c *Client, b net.Conn, log *soundLog) {
	t.Helper()
	body := encodeStatus(Status{State: Playing})
	if _, err := b.Write(append(binary.BigEndian.AppendUint32(nil, uint32(1+len(body))), append([]byte{msgStatus}, body...)...)); err != nil {
		t.Fatalf("the connection has ended: %v (%v)", err, c.Err())
	}
	hear(t, log.status)
}

func send(t *testing.T, b net.Conn, msgs ...[]byte) {
	t.Helper()
	for _, m := range msgs {
		if _, err := b.Write(m); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClientAudio(t *testing.T) {
	_, b, log := rawAudioClient(t, KindAV, 1)
	first := []byte{
		0, 0, 0, 34, 13, // length, type
		0, 0, 0, 0, 0, 0, 0, 1, // stream
		0, 0, 0, 0, 0, 0, 0, 1, // sequence
		0, 0, 0, 0, 0x3b, 0x9a, 0xca, 0, // one second
		0, 0, 0, 1, // frames
		1,                      // discontinuity
		0x12, 0x34, 0xff, 0xfe, // one stereo frame
	}
	send(t, b, []byte{
		0, 0, 0, 20, 12,
		0, 0, 0, 0, 0, 0, 0, 1,
		0, 0, 0xbb, 0x80, 2, 0, 0, 0x10, 0, 0, 0,
	}, first, soundMsg(1, 2, 2*time.Second, 1, 2, 3, 4), soundMsg(1, 3, time.Second, 5, 6))
	if got, want := hear(t, log.states), (AudioState{Gen: 1, Rate: 48000, Channels: 2, MaxFrames: 4096}); got != want {
		t.Fatalf("state = %+v, want %+v", got, want)
	}
	for i, want := range []AudioChunk{
		{Gen: 1, Seq: 1, PTS: time.Second, Discontinuity: true, Channels: 2, Samples: []int16{0x1234, -2}},
		{Gen: 1, Seq: 2, PTS: 2 * time.Second, Channels: 2, Samples: []int16{1, 2, 3, 4}},
		{Gen: 1, Seq: 3, PTS: time.Second, Channels: 2, Samples: []int16{5, 6}}, // times may go back
	} {
		got := hear(t, log.chunks)
		if got.Gen != want.Gen || got.Seq != want.Seq || got.PTS != want.PTS || got.Discontinuity != want.Discontinuity ||
			got.Channels != want.Channels || !slices.Equal(got.Samples, want.Samples) {
			t.Fatalf("chunk %d = %+v, want %+v", i, got, want)
		}
	}
	// It ends early, and says why.
	send(t, b, stateMsg(1, 0, 0, 0, "broken track"))
	if got, want := hear(t, log.states), (AudioState{Gen: 1, Reason: "broken track"}); got != want {
		t.Fatalf("state = %+v, want %+v", got, want)
	}
}

func TestClientAudioDropsOldStreams(t *testing.T) {
	c, b, log := rawAudioClient(t, KindAV, 3)
	send(t, b,
		stereo(1), soundMsg(1, 7, 0, 1, 1), soundMsg(2, 1, 0, 1, 1), stateMsg(2, 0, 0, 0, "old"),
		stereo(3), soundMsg(3, 1, -time.Millisecond, 9, 9), soundMsg(3, 2, time.Second, 3, 3),
		soundMsg(1, 8, 0, 1, 1), // still on its way
	)
	settle(t, c, b, log)
	if st := hear(t, log.states); st.Gen != 3 {
		t.Fatalf("state of stream %d was passed on", st.Gen)
	}
	if ch := hear(t, log.chunks); ch.Gen != 3 || ch.Seq != 2 {
		t.Fatalf("chunk %d of stream %d was passed on", ch.Seq, ch.Gen)
	}
	// After Stop there is no current stream, and all that comes is old.
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	send(t, b, soundMsg(3, 3, 0, 1, 1), stateMsg(3, 0, 0, 0, "late"))
	settle(t, c, b, log)
	if len(log.states)+len(log.chunks) != 0 {
		t.Fatalf("%d states and %d chunks of old streams were passed on", len(log.states), len(log.chunks))
	}
}

func refusedAudio() map[string][][]byte {
	silence := make([]int16, 2*4097)
	withFrames := func(length, frames uint32) []byte {
		return append(soundHeader(length, 1, 1, 0, frames, 0), make([]byte, 64)...)
	}
	return map[string][][]byte{
		"rate 44100":                {stateMsg(1, 44100, 2, 4096, "")},
		"three channels":            {stateMsg(1, 48000, 3, 4096, "")},
		"largest chunk 0":           {stateMsg(1, 48000, 2, 0, "")},
		"largest chunk 4097":        {stateMsg(1, 48000, 2, 4097, "")},
		"sound with a reason":       {stateMsg(1, 48000, 2, 4096, "why")},
		"no sound at a rate":        {stateMsg(1, 48000, 0, 0, "")},
		"reason of 1025 bytes":      {stateMsg(1, 0, 0, 0, strings.Repeat("x", 1025))},
		"reason that is not UTF-8":  {stateMsg(1, 0, 0, 0, "\xff")},
		"state cut short":           {{0, 0, 0, 3, 12, 0, 0}},
		"chunk before its state":    {soundMsg(1, 1, 0, 1, 1)},
		"chunk after no sound":      {stateMsg(1, 0, 0, 0, ""), soundMsg(1, 1, 0, 1, 1)},
		"sound after no sound":      {stateMsg(1, 0, 0, 0, ""), stereo(1)},
		"sound announced twice":     {stereo(1), stereo(1)},
		"no frames":                 {stereo(1), soundMsg(1, 1, 0)},
		"4097 frames":               {stereo(1), soundMsg(1, 1, 0, silence...)},
		"more frames than it said":  {stateMsg(1, 48000, 2, 1, ""), soundMsg(1, 1, 0, 1, 1, 1, 1)},
		"one byte short":            {stereo(1), withFrames(1+29+3, 1)},
		"one byte long":             {stereo(1), withFrames(1+29+5, 1)},
		"length below the header":   {stereo(1), {0, 0, 0, 29, 13}},
		"sequence that repeats":     {stereo(1), soundMsg(1, 5, 0, 1, 1), soundMsg(1, 5, 0, 1, 1)},
		"sequence that starts at 0": {stereo(1), soundMsg(1, 0, 0, 1, 1)},
		"state of an unopened one":  {stereo(2)},
		"chunk of an unopened one":  {stereo(1), soundMsg(2, 1, 0, 1, 1)},
		"stream 0":                  {soundMsg(0, 1, 0, 1, 1)},
	}
}

func TestClientAudioRefuses(t *testing.T) {
	refuse := func(kind string, msgs [][]byte) func(*testing.T) {
		return func(t *testing.T) {
			c, b, _ := rawAudioClient(t, kind, 1)
			go func() {
				for _, m := range msgs {
					_, _ = b.Write(m)
				}
			}()
			waitDead(t, c)
			if !errors.Is(c.Err(), ErrProtocol) {
				t.Fatalf("Err = %v, want ErrProtocol", c.Err())
			}
		}
	}
	for name, msgs := range refusedAudio() {
		t.Run(name, refuse(KindAV, msgs))
	}
	t.Run("state in a video session", refuse(KindVideo, [][]byte{stereo(1)}))
	t.Run("chunk in a video session", refuse(KindVideo, [][]byte{soundMsg(1, 1, 0, 1, 1)}))
}

func TestClientAudioAllocates(t *testing.T) {
	for name, msg := range map[string][]byte{
		"4 GiB":       {0xff, 0xff, 0xff, 0xff, 13},
		"4 GiB state": {0xff, 0xff, 0xff, 0xff, 12},
		"no body":     soundHeader(1+29+4096*4, 1, 1, 0, 4096, 0),
	} {
		t.Run(name, func(t *testing.T) {
			c, b, log := rawAudioClient(t, KindAV, 1)
			send(t, b, stereo(1))
			hear(t, log.states)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			send(t, b, msg)
			_ = b.Close()
			waitDead(t, c)
			runtime.ReadMemStats(&after)
			if n := after.TotalAlloc - before.TotalAlloc; n >= 64<<10 {
				t.Fatalf("allocated %d bytes", n)
			}
		})
	}
}

func TestClientAudioReason(t *testing.T) {
	for raw, want := range map[string]string{
		"no \x1b[31mdecoder\x07\n": "no decoder",
		"\x1b[0m":                  unprintableWorkerErr,
		"":                         "",
		strings.Repeat("x", 1024):  strings.Repeat("x", 1024),
	} {
		_, b, log := rawAudioClient(t, KindAV, 1)
		send(t, b, stateMsg(1, 0, 0, 0, raw))
		if got := hear(t, log.states).Reason; got != want {
			t.Errorf("reason %q arrived as %q, want %q", raw, got, want)
		}
	}
}

func FuzzClientAudio(f *testing.F) {
	f.Add(slices.Concat(stereo(2), soundMsg(2, 1, 0, 1, 2), soundMsg(1, 1, 0, 1, 2), stateMsg(2, 0, 0, 0, "why")))
	f.Add(slices.Concat(stereo(2), soundMsg(2, 1, -1, 1, 2), soundMsg(2, 3, 1<<40, 1, 2)))
	for _, msgs := range refusedAudio() {
		f.Add(slices.Concat(msgs...))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		a, b := net.Pipe()
		var seq uint64
		state, ended := false, false
		c := NewClientWithOptions(a, ClientOptions{
			OnAudioState: func(s AudioState) {
				if s.Gen != 2 || ended || s.Channels != 0 && (state || s.Rate != AudioSampleRate || s.Channels > MaxAudioChannels || s.MaxFrames < 1 || s.MaxFrames > MaxAudioChunkFrames || s.Reason != "") {
					t.Errorf("state %+v (had one: %v, ended: %v)", s, state, ended)
				}
				assertCleanWorkerStr(t, s.Reason, false)
				state, ended = true, s.Channels == 0
			},
			OnAudio: func(ch AudioChunk) {
				n := len(ch.Samples)
				if ch.Gen != 2 || !state || ended || ch.Seq <= seq || ch.PTS < 0 || ch.Channels < 1 || n == 0 || n%ch.Channels != 0 || n/ch.Channels > MaxAudioChunkFrames {
					t.Errorf("chunk %d of stream %d after %d: %v, %d samples in %d channels", ch.Seq, ch.Gen, seq, ch.PTS, n, ch.Channels)
				}
				seq = ch.Seq
			},
		})
		go func() {
			buf := make([]byte, 64)
			for {
				if _, err := b.Read(buf); err != nil {
					return
				}
			}
		}()
		_ = c.Handshake(KindAV)
		_, _ = c.OpenStream(StreamRequest{})
		_, _ = c.OpenStream(StreamRequest{})
		_, _ = b.Write(data)
		_ = b.Close()
		<-c.Dead()
	})
}
