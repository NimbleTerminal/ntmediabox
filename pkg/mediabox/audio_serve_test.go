// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// soundDecoder is a decoder of streams that also has their sound: the state
// and the chunks that the test puts there.
type soundDecoder struct {
	*streamDecoder

	mu            sync.Mutex
	st            AudioState
	known         bool
	due           []AudioChunk
	stateCalls    int
	chunkCalls    int
	statusCalls   int
	frameCalls    int
	endAfterSound bool        // Status is Ended once no sound is due any more
	changeState   *AudioState // what AudioState says after it has said st
}

func newSoundDecoder() *soundDecoder {
	d := &soundDecoder{streamDecoder: newStreamDecoder()}
	d.drain = true
	return d
}

var stereoState = AudioState{Rate: 48000, Channels: 2, MaxFrames: 4096}

func (d *soundDecoder) put(st *AudioState, chunks ...AudioChunk) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st != nil {
		d.st, d.known = *st, true
	}
	d.due = append(d.due, chunks...)
}

func (d *soundDecoder) LoadStream(req StreamRequest, r io.Reader) error {
	d.mu.Lock()
	d.known, d.due = false, nil
	d.mu.Unlock()
	if err := d.streamDecoder.LoadStream(req, r); err != nil {
		return err
	}
	return d.op("stream")
}

func (d *soundDecoder) AudioState() (AudioState, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stateCalls++
	st, known := d.st, d.known
	if known && d.changeState != nil {
		d.st, d.changeState = *d.changeState, nil
	}
	return st, known
}

func (d *soundDecoder) AudioChunk() (AudioChunk, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.chunkCalls++
	if len(d.due) == 0 {
		return AudioChunk{}, false
	}
	c := d.due[0]
	d.due = d.due[1:]
	return c, true
}

func (d *soundDecoder) Status() (Status, error) {
	s, err := d.streamDecoder.Status()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statusCalls++
	s.Position = time.Duration(d.statusCalls) // so that every round sends one
	if d.endAfterSound && len(d.due) == 0 {
		s.State = Ended
	}
	return s, err
}

func (d *soundDecoder) Frame(w, h int) ([]byte, int, int, error) {
	d.mu.Lock()
	d.frameCalls++
	d.mu.Unlock()
	return d.streamDecoder.Frame(w, h)
}

func (d *soundDecoder) calls() (state, chunk, status, frame int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stateCalls, d.chunkCalls, d.statusCalls, d.frameCalls
}

func chunkAt(at time.Duration, samples ...int16) AudioChunk {
	return AudioChunk{PTS: at, Channels: 2, Samples: samples}
}

// soundSession is Serve and a Client joined, with the test turning the clock.
type soundSession struct {
	t     *testing.T
	d     *soundDecoder
	c     *Client
	ticks chan time.Time
	done  chan error

	rounds int

	mu     sync.Mutex
	events []string // in the order in which the client was told
	states []AudioState
	chunks []AudioChunk
}

func newSoundSession(t *testing.T, kind string) *soundSession {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	s := &soundSession{t: t, d: newSoundDecoder(), ticks: make(chan time.Time), done: make(chan error, 1)}
	go func() {
		s.done <- serve(b, func(string) (Decoder, error) { return s.d, nil }, s.ticks)
		_ = b.Close()
	}()
	note := func(format string, args ...any) { s.events = append(s.events, fmt.Sprintf(format, args...)) }
	s.c = NewClientWithOptions(a, ClientOptions{
		OnStatus: func(st Status) {
			s.mu.Lock()
			defer s.mu.Unlock()
			note("status %d", st.State)
		},
		OnFrame: func(f Frame) {
			s.mu.Lock()
			defer s.mu.Unlock()
			note("frame")
		},
		OnAudioState: func(st AudioState) {
			s.mu.Lock()
			defer s.mu.Unlock()
			note("state %d", st.Channels)
			s.states = append(s.states, st)
		},
		OnAudio: func(c AudioChunk) {
			s.mu.Lock()
			defer s.mu.Unlock()
			note("chunk %d", c.Seq)
			c.Samples = slices.Clone(c.Samples)
			s.chunks = append(s.chunks, c)
		},
	})
	if err := s.c.Handshake(kind); err != nil {
		t.Fatal(err)
	}
	return s
}

// open starts a stream and returns once the decoder has it.
func (s *soundSession) open() uint64 {
	s.t.Helper()
	s.d.streamDecoder.mu.Lock()
	s.d.ops = nil
	s.d.streamDecoder.mu.Unlock()
	st := openStream(s.t, s.c)
	waitDecoder(s.t, s.d.fakeDecoder, "stream")
	return st.Gen()
}

// tick lets Serve do n rounds and waits until the client has been told all of
// them. That takes two rounds more, the second of which may still be going on:
// Serve writes to a pipe, so a round that has been written has been read, and
// what was read before that has been passed on.
func (s *soundSession) tick(n int) {
	s.t.Helper()
	for range n + 2 {
		s.rounds++
		select {
		case s.ticks <- time.Time{}:
		case err := <-s.done:
			s.t.Fatalf("Serve ended: %v (client: %v)", err, s.c.Err())
		case <-time.After(patience):
			s.t.Fatal("Serve does not take a tick")
		}
	}
}

func (s *soundSession) take() (events []string, states []AudioState, chunks []AudioChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	events, states, chunks = s.events, s.states, s.chunks
	s.events, s.states, s.chunks = nil, nil, nil
	return events, states, chunks
}

func TestServeAudio(t *testing.T) {
	s := newSoundSession(t, KindAV)
	gen := s.open()
	s.tick(2)
	if _, states, chunks := s.take(); len(states)+len(chunks) != 0 {
		t.Fatalf("sound before the decoder knew any: %v, %v", states, chunks)
	}
	many := make([]AudioChunk, 70)
	for i := range many {
		many[i] = chunkAt(time.Duration(i)*time.Second, int16(i), -int16(i))
	}
	many[3].Discontinuity = true
	many[4].Gen, many[4].Seq = 99, 99 // Serve's to say
	s.d.put(&stereoState, many...)
	s.tick(2)
	events, states, chunks := s.take()
	want := stereoState
	want.Gen = gen
	if len(states) != 1 || states[0] != want {
		t.Fatalf("states = %+v, want one, %+v", states, want)
	}
	for len(events) > 0 && strings.HasPrefix(events[0], "status") { // of rounds before there was sound
		events = events[1:]
	}
	if len(events) == 0 || events[0] != "state 2" {
		t.Fatalf("events = %v, want the state first", events)
	}
	if len(chunks) != len(many) {
		t.Fatalf("%d chunks, want %d", len(chunks), len(many))
	}
	if events[64] != "chunk 64" || !strings.HasPrefix(events[65], "status") {
		t.Fatalf("events = %v, want 64 chunks in the first round and then a status", events)
	}
	for i, c := range chunks {
		if c.Gen != gen || c.Seq != uint64(i+1) || c.PTS != many[i].PTS || c.Discontinuity != (i == 3) || !slices.Equal(c.Samples, many[i].Samples) {
			t.Fatalf("chunk %d = %+v, want stream %d and %+v", i, c, gen, many[i])
		}
	}

	next := s.open()
	s.d.put(&AudioState{Rate: 48000, Channels: 1, MaxFrames: 1024}, AudioChunk{Channels: 1, Samples: []int16{7}})
	s.tick(2)
	_, states, chunks = s.take()
	if len(states) != 1 || states[0].Gen != next || states[0].Channels != 1 || len(chunks) != 1 || chunks[0].Gen != next || chunks[0].Seq != 1 {
		t.Fatalf("the next stream: states %+v, chunks %+v", states, chunks)
	}
}

func TestServeAudioBeforeEnded(t *testing.T) {
	s := newSoundSession(t, KindAV)
	s.open()
	s.d.endAfterSound = true
	s.d.put(&stereoState, chunkAt(0, 1, 1), chunkAt(time.Second, 2, 2))
	s.tick(2)
	events, _, _ := s.take()
	if want := []string{"state 2", "chunk 1", "chunk 2", fmt.Sprintf("status %d", Ended)}; !slices.Equal(events[:min(4, len(events))], want) {
		t.Fatalf("events = %v, want %v first", events, want)
	}
}

func TestServeAudioWithoutPictureSize(t *testing.T) {
	s := newSoundSession(t, KindAV)
	s.open()
	s.d.put(&stereoState, chunkAt(0, 1, 1))
	s.tick(2)
	if _, states, chunks := s.take(); len(states) != 1 || len(chunks) != 1 {
		t.Fatalf("%d states and %d chunks without a picture size, want 1 and 1", len(states), len(chunks))
	}
	if _, _, _, frames := s.d.calls(); frames != 0 {
		t.Fatal("a picture was asked for without a size")
	}
}

// withPictures makes every round of a session send one.
func (s *soundSession) withPictures() {
	s.t.Helper()
	s.d.frameFn = func(w, h int) ([]byte, int, int, error) { return make([]byte, w*h*4), w, h, nil }
	if err := s.c.Resize(2, 2); err != nil {
		s.t.Fatal(err)
	}
}

func count(events []string, what string) (n int) {
	for _, e := range events {
		if strings.HasPrefix(e, what) {
			n++
		}
	}
	return n
}

func TestServeAudioEndsEarly(t *testing.T) {
	s := newSoundSession(t, KindAV)
	s.withPictures()
	s.open()
	s.d.put(&stereoState, chunkAt(0, 1, 1))
	s.tick(2)
	s.take()
	s.d.put(&AudioState{Reason: "broken\xff track " + strings.Repeat("ä", 600)}, chunkAt(0, 2, 2))
	s.tick(5)
	events, states, chunks := s.take()
	if len(states) != 1 || states[0].Channels != 0 || !strings.HasPrefix(states[0].Reason, "broken") || len(states[0].Reason) > MaxErrBytes {
		t.Fatalf("states = %+v, want one that ends the sound", states)
	}
	if len(chunks) != 0 {
		t.Fatalf("%d chunks after the end", len(chunks))
	}
	if n := count(events, "frame"); n < 5 {
		t.Fatalf("%d pictures in 5 rounds", n)
	}
	if n := count(events, fmt.Sprintf("status %d", Failed)); n != 0 {
		t.Fatal("the video failed with its sound")
	}
}

func TestServeAudioDecoderMistakes(t *testing.T) {
	mono := AudioState{Rate: 48000, Channels: 1, MaxFrames: 4096}
	small := AudioState{Rate: 48000, Channels: 2, MaxFrames: 1}
	for name, put := range map[string]func(*soundDecoder){
		"rate":                func(d *soundDecoder) { d.put(&AudioState{Rate: 44100, Channels: 2, MaxFrames: 4096}) },
		"channels":            func(d *soundDecoder) { d.put(&AudioState{Rate: 48000, Channels: 3, MaxFrames: 4096}) },
		"negative channels":   func(d *soundDecoder) { d.put(&AudioState{Rate: 48000, Channels: -1, MaxFrames: 4096}) },
		"largest chunk 0":     func(d *soundDecoder) { d.put(&AudioState{Rate: 48000, Channels: 2}) },
		"largest chunk 4097":  func(d *soundDecoder) { d.put(&AudioState{Rate: 48000, Channels: 2, MaxFrames: 4097}) },
		"no frames":           func(d *soundDecoder) { d.put(&stereoState, chunkAt(0)) },
		"4097 frames":         func(d *soundDecoder) { d.put(&stereoState, chunkAt(0, make([]int16, 2*4097)...)) },
		"larger than it said": func(d *soundDecoder) { d.put(&small, chunkAt(0, 1, 1, 1, 1)) },
		"half a frame":        func(d *soundDecoder) { d.put(&stereoState, chunkAt(0, 1, 1, 1)) },
		"other channels":      func(d *soundDecoder) { d.put(&mono, chunkAt(0, 1, 1)) },
		"chunk before state":  func(d *soundDecoder) { d.put(nil, chunkAt(0, 1, 1)) },
		"another state of it": func(d *soundDecoder) { d.put(&stereoState); d.changeState = &mono },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSoundSession(t, KindAV)
			s.withPictures()
			s.open()
			put(s.d)
			s.tick(5)
			events, states, chunks := s.take()
			if len(states) == 0 || states[len(states)-1].Channels != 0 || states[len(states)-1].Reason == "" {
				t.Fatalf("states = %+v, want the last to end the sound with a reason", states)
			}
			if len(chunks) != 0 {
				t.Fatalf("%d chunks reached the client", len(chunks))
			}
			if n := count(events, "frame"); n < 5 {
				t.Fatalf("%d pictures in 5 rounds", n)
			}
			if n := count(events, fmt.Sprintf("status %d", Failed)); n != 0 {
				t.Fatal("the video failed with its sound")
			}
			s.open()
			s.d.put(&stereoState, chunkAt(0, 1, 1))
			s.tick(2)
			if _, states, chunks := s.take(); len(states) != 1 || states[0].Channels != 2 || len(chunks) != 1 {
				t.Fatalf("the next stream: states %+v and %d chunks, want sound", states, len(chunks))
			}
		})
	}
}

func TestServeAudioStatusRate(t *testing.T) {
	for _, kind := range []string{KindVideo, KindAV} {
		s := newSoundSession(t, kind)
		s.withPictures()
		s.open()
		for range 10 {
			s.d.put(&stereoState, chunkAt(0, 1, 1), chunkAt(0, 1, 1), chunkAt(0, 1, 1))
			s.tick(0)
		}
		_, _, status, frame := s.d.calls()
		// The last round may still be under way.
		if status < s.rounds-1 || status > s.rounds || frame < s.rounds-1 || frame > s.rounds {
			t.Errorf("%s: %d rounds asked for %d statuses and %d pictures", kind, s.rounds, status, frame)
		}
		if _, _, chunks := s.take(); kind == KindAV && len(chunks) != 30 {
			t.Errorf("%d chunks, want 30", len(chunks))
		}
	}
}

// A decoder that has sound makes no difference to a "video" session: these
// bytes were recorded with the code from before sound (280139c).
func TestServeVideoIsUnchanged(t *testing.T) {
	d := newSoundDecoder()
	d.put(&stereoState, chunkAt(0, 1, 1))
	got := videoSessionBytes(t, d, d.fakeDecoder)
	if hex.EncodeToString(got) != videoSessionBefore {
		t.Fatalf("a video session wrote\n%x\nwant\n%s", got, videoSessionBefore)
	}
	if state, chunk, _, _ := d.calls(); state+chunk != 0 {
		t.Fatalf("the decoder was asked for sound %d times", state+chunk)
	}
}

// videoSessionBytes returns what Serve writes in a short session: a stream is
// opened, read, played, seeked and stopped.
func videoSessionBytes(t *testing.T, d Decoder, f *fakeDecoder) []byte {
	t.Helper()
	f.frameFn = func(w, h int) ([]byte, int, int, error) { return bytes.Repeat([]byte{7}, w*h*4), w, h, nil }
	host, worker := net.Pipe()
	defer func() { _ = host.Close() }()
	ticks := make(chan time.Time)
	go func() {
		_ = serve(worker, func(string) (Decoder, error) { return d, nil }, ticks)
		_ = worker.Close()
	}()
	var out bytes.Buffer
	read := make(chan struct{})
	go func() { _, _ = io.Copy(&out, host); close(read) }()
	round := func() { ticks <- time.Time{} }
	send := func(op string, typ byte, payload []byte) {
		if err := writeMsg(host, typ, payload); err != nil {
			t.Fatal(err)
		}
		if op != "" {
			waitDecoder(t, f, op)
		}
	}
	send("", msgHello, []byte("video"))
	send("", msgResize, []byte{0, 0, 0, 2, 0, 0, 0, 1})
	send("stream", msgOpenStream, encodeOpenStream(1, StreamRequest{}))
	round()
	send("play", msgPlay, nil)
	round()
	round()
	send("seek", msgSeek, append(u64(2), u64(uint64(time.Second))...))
	round()
	send("unload", msgClose, u64(3))
	round()
	round()
	_ = host.Close()
	<-read
	return out.Bytes()
}

const videoSessionBefore = "" +
	"0000001f0800000000000000010000000000000000010000000df84758000000000000" +
	"00000021090000000000000001000000000000000100000002000000010707070707070707" +
	"0000001f0800000000000000010300000000000000020000000df84758000000000000" +
	"00000021090000000000000001000000000000000200000002000000010707070707070707" +
	"0000001f0800000000000000010300000000000000030000000df84758000000000000" +
	"00000021090000000000000001000000000000000300000002000000010707070707070707" +
	"0000001f0800000000000000020300000000000000040000000df84758000000000000" +
	"00000021090000000000000002000000000000000400000002000000010707070707070707" +
	"0000001f08000000000000000300000000000000000000000000000000000000000000"
