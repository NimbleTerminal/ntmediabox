// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"testing"
	"time"
)

const patience = 10 * time.Second

// streamDecoder is a fakeDecoder that also takes streams. It hands each
// reader to the test, which decides when to read.
type streamDecoder struct {
	*fakeDecoder
	readers chan io.Reader
	reqs    chan StreamRequest
	err     error
	stall   chan struct{} // LoadStream waits for it, if set
	drain   bool          // read and discard every stream instead of handing it over
}

func newStreamDecoder() *streamDecoder {
	return &streamDecoder{
		fakeDecoder: &fakeDecoder{},
		readers:     make(chan io.Reader, 16),
		reqs:        make(chan StreamRequest, 16),
	}
}

func (d *streamDecoder) LoadStream(req StreamRequest, r io.Reader) error {
	if d.err != nil {
		return d.err
	}
	if d.stall != nil {
		<-d.stall
	}
	if d.drain {
		go func() { _, _ = io.Copy(io.Discard, r) }()
		return nil
	}
	d.readers <- r
	d.reqs <- req
	return d.op("stream")
}

func (d *streamDecoder) reader(t *testing.T) io.Reader {
	t.Helper()
	select {
	case r := <-d.readers:
		return r
	case <-time.After(patience):
		t.Fatal("the decoder was not given a stream")
		return nil
	}
}

func serveDecoder(t *testing.T, d Decoder) (*Client, chan Status) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	go func() { _ = Serve(b, func(string) (Decoder, error) { return d, nil }); _ = b.Close() }()
	statuses := make(chan Status, 256)
	c := NewClientWithGen(a, func(s Status) {
		select {
		case statuses <- s:
		default:
		}
	}, nil)
	if err := c.Handshake("video"); err != nil {
		t.Fatal(err)
	}
	return c, statuses
}

func openStream(t *testing.T, c *Client) *Stream {
	t.Helper()
	s, err := c.OpenStream(StreamRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func patient(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	t.Cleanup(cancel)
	return ctx
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// fillWindow writes until the window is full and returns the bytes accepted.
func fillWindow(t *testing.T, s *Stream) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	n, err := s.Write(ctx, make([]byte, StreamWindowBytes+MaxStreamChunkBytes))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Write = %d, %v; want it to block until the deadline", n, err)
	}
	return n
}

func TestStreamDelivers(t *testing.T) {
	d := newStreamDecoder()
	c, _ := serveDecoder(t, d)
	want := randomBytes(10 << 20)
	limits := Limits{MaxWidth: 1920, MaxHeight: 1080, MaxPixels: 1920 * 1080}
	s, err := c.OpenStream(StreamRequest{Limits: limits})
	if err != nil {
		t.Fatal(err)
	}
	if s.Gen() != c.Gen() {
		t.Fatalf("stream gen %d, client gen %d", s.Gen(), c.Gen())
	}
	got := make(chan []byte, 1)
	r := d.reader(t)
	go func() { b, _ := io.ReadAll(r); got <- b }()
	// An odd first piece, so later chunks straddle the end of the worker's ring.
	for _, p := range [][]byte{want[:1001], want[1001:]} {
		if n, err := s.Write(patient(t), p); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if err := s.End(); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got: // ReadAll returned, so End reached the reader as io.EOF
		if !bytes.Equal(b, want) {
			t.Fatalf("got %d bytes, not the %d sent", len(b), len(want))
		}
	case <-time.After(patience):
		t.Fatal("the reader never ended")
	}
	if got := <-d.reqs; got.Limits != limits {
		t.Fatalf("limits %+v", got.Limits)
	}
	if _, err := s.Write(patient(t), []byte("x")); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Write after End = %v", err)
	}
}

func TestStreamWindowBlocks(t *testing.T) {
	d := newStreamDecoder()
	c, _ := serveDecoder(t, d)
	s := openStream(t, c)
	r := d.reader(t)
	if n := fillWindow(t, s); n != StreamWindowBytes {
		t.Fatalf("accepted %d bytes, want the window of %d", n, StreamWindowBytes)
	}
	// Reading opens the window by exactly what was read.
	if _, err := io.ReadFull(r, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Write(patient(t), make([]byte, 1000)); n != 1000 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if n := fillWindow(t, s); n != 0 {
		t.Fatalf("accepted %d bytes past the window", n)
	}
	if c.Err() != nil {
		t.Fatal(c.Err())
	}
}

func TestControlsPassAFullWindow(t *testing.T) {
	d := newStreamDecoder()
	c, _ := serveDecoder(t, d)
	s := openStream(t, c)
	fillWindow(t, s)
	go func() { _, _ = s.Write(patient(t), []byte("blocked")) }()
	if err := c.Pause(); err != nil {
		t.Fatal(err)
	}
	waitDecoder(t, d.fakeDecoder, "pause")
}

// A decoder that is slow to load must not hold up the host: the reader's keys
// go out over the same connection as the media.
func TestStalledDecoderDoesNotBlockTheHost(t *testing.T) {
	d := newStreamDecoder()
	d.stall = make(chan struct{})
	c, _ := serveDecoder(t, d)
	s := openStream(t, c)
	if n := fillWindow(t, s); n != StreamWindowBytes {
		t.Fatalf("accepted %d bytes while the decoder was loading", n)
	}
	sent := make(chan error, 1)
	go func() { sent <- c.Pause() }()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Pause waited for the decoder")
	}
	close(d.stall)
	waitDecoder(t, d.fakeDecoder, "pause")
	if c.Err() != nil {
		t.Fatal(c.Err())
	}
}

func TestStreamReplaced(t *testing.T) {
	for name, replace := range map[string]func(*Client) error{
		"file":   func(c *Client) error { return c.Open("clip.mp4") },
		"stream": func(c *Client) error { _, err := c.OpenStream(StreamRequest{}); return err },
		"stop":   (*Client).Stop,
	} {
		t.Run(name, func(t *testing.T) {
			d := newStreamDecoder()
			c, _ := serveDecoder(t, d)
			s := openStream(t, c)
			r := d.reader(t)
			fillWindow(t, s)
			wrote := make(chan error, 1)
			go func() { _, err := s.Write(patient(t), []byte("blocked")); wrote <- err }()
			if err := replace(c); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-wrote:
				if !errors.Is(err, ErrStreamClosed) {
					t.Fatalf("blocked Write = %v", err)
				}
			case <-time.After(patience):
				t.Fatal("Write stayed blocked")
			}
			// The old reader fails instead of handing out what is left.
			read := make(chan error, 1)
			go func() { _, err := io.Copy(io.Discard, r); read <- err }()
			select {
			case err := <-read:
				if !errors.Is(err, ErrStreamClosed) {
					t.Fatalf("old reader = %v", err)
				}
			case <-time.After(patience):
				t.Fatal("the old reader stayed blocked")
			}
			if err := s.End(); !errors.Is(err, ErrStreamClosed) {
				t.Fatalf("End = %v", err)
			}
			if c.Err() != nil {
				t.Fatal(c.Err())
			}
		})
	}
}

// Closing the connection releases both ends, so a decoder's pump can finish
// before Close.
func TestStreamEndsWithConnection(t *testing.T) {
	d := newStreamDecoder()
	c, _ := serveDecoder(t, d)
	s := openStream(t, c)
	r := d.reader(t)
	fillWindow(t, s)
	wrote, read := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.Write(context.Background(), []byte("blocked")); wrote <- err }()
	_ = c.Close()
	go func() { _, err := io.Copy(io.Discard, r); read <- err }()
	for what, want := range map[string]struct {
		ch  chan error
		err error
	}{"Write": {wrote, io.ErrClosedPipe}, "Read": {read, ErrStreamClosed}} {
		select {
		case err := <-want.ch:
			if !errors.Is(err, want.err) {
				t.Fatalf("%s = %v, want %v", what, err, want.err)
			}
		case <-time.After(patience):
			t.Fatalf("%s stayed blocked", what)
		}
	}
}

// A command that raises the generation is not a new stream.
func TestStreamSurvivesGenBump(t *testing.T) {
	d := newStreamDecoder()
	c, _ := serveDecoder(t, d)
	s := openStream(t, c)
	r := d.reader(t)
	fillWindow(t, s)
	if err := c.SelectTrack("sub", "1"); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, r) }()
	want := 2 * StreamWindowBytes // needs acknowledgements under the old name
	if n, err := s.Write(patient(t), make([]byte, want)); n != want || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
}

func waitFailed(t *testing.T, statuses chan Status, gen uint64) Status {
	t.Helper()
	deadline := time.After(patience)
	for {
		select {
		case s := <-statuses:
			if s.Gen == gen && s.State == Failed {
				return s
			}
		case <-deadline:
			t.Fatal("no Failed status")
		}
	}
}

func TestStreamUnsupported(t *testing.T) {
	refusing := newStreamDecoder()
	refusing.err = errors.New("no such thing")
	for name, d := range map[string]Decoder{"no interface": &fakeDecoder{}, "refused": refusing} {
		t.Run(name, func(t *testing.T) {
			c, statuses := serveDecoder(t, d)
			s := openStream(t, c)
			if st := waitFailed(t, statuses, s.Gen()); st.Err == "" {
				t.Fatal("failed without a reason")
			}
			// Bytes already on their way are dropped, and the worker lives on.
			if _, err := s.Write(patient(t), make([]byte, 100)); err != nil {
				t.Fatal(err)
			}
			if err := c.Open("clip.mp4"); err != nil {
				t.Fatal(err)
			}
			for st := range statuses {
				if st.Gen == c.Gen() && st.State == Paused {
					break
				}
			}
			if c.Err() != nil {
				t.Fatal(c.Err())
			}
		})
	}
}

func TestLiveReachesTheDecoder(t *testing.T) {
	d := newStreamDecoder()
	c, _ := serveDecoder(t, d)
	for _, live := range []bool{true, false} {
		if _, err := c.OpenStream(StreamRequest{Live: live}); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-d.reqs:
			if got.Live != live {
				t.Fatalf("Live = %v, want %v", got.Live, live)
			}
		case <-time.After(patience):
			t.Fatal("the decoder was not given a stream")
		}
	}
}

func TestOpenStreamNotLiveIsUnchanged(t *testing.T) {
	req := StreamRequest{Limits: Limits{MaxWidth: 640, MaxHeight: 360, MaxPixels: 230400}}
	b := encodeOpenStream(7, req)
	want := []byte{0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 2, 0x80, 0, 0, 1, 0x68, 0, 0, 0, 0, 0, 3, 0x84, 0}
	if !bytes.Equal(b, want) {
		t.Fatalf("encoded % x", b)
	}
	gen, got, ok := parseOpenStream(b)
	if !ok || gen != 7 || got != req {
		t.Fatalf("parsed %d %+v %v", gen, got, ok)
	}
}

func TestOpenStreamLiveRoundTrip(t *testing.T) {
	req := StreamRequest{Limits: Limits{MaxWidth: 640}, Live: true}
	b := encodeOpenStream(9, req)
	if len(b) != openStreamBytes+1 || b[openStreamBytes] != 1 {
		t.Fatalf("encoded % x", b)
	}
	if gen, got, ok := parseOpenStream(b); !ok || gen != 9 || got != req {
		t.Fatalf("parsed %d %+v %v", gen, got, ok)
	}
}

func TestOpenStreamRejectsUnknownFlags(t *testing.T) {
	base := encodeOpenStream(1, StreamRequest{})
	for _, flags := range []byte{2, 3, 0x80, 0xff} {
		if _, _, ok := parseOpenStream(append(slices.Clone(base), flags)); ok {
			t.Errorf("flags %#x accepted", flags)
		}
	}
	if _, req, ok := parseOpenStream(append(slices.Clone(base), 0)); !ok || req.Live {
		t.Errorf("a zero flags byte: %+v %v", req, ok)
	}
	if _, _, ok := parseOpenStream(append(slices.Clone(base), 1, 0)); ok {
		t.Error("26 bytes accepted")
	}
}

func streamMsg(typ byte, gen uint64, rest ...byte) []byte {
	var b bytes.Buffer
	_ = writeMsg(&b, typ, u64(gen), rest)
	return b.Bytes()
}

func openStreamMsg(gen uint64) []byte { return streamMsg(msgOpenStream, gen, make([]byte, 16)...) }

// rawWorker runs serve without ticks, so it never acknowledges.
func rawWorker(t *testing.T, d Decoder) (net.Conn, chan error) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	done := make(chan error, 1)
	go func() {
		done <- serve(b, func(string) (Decoder, error) { return d, nil }, make(chan time.Time))
		_ = b.Close()
	}()
	if err := writeMsg(a, msgHello, []byte("video")); err != nil {
		t.Fatal(err)
	}
	return a, done
}

func wantProtocolError(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("serve = %v, want ErrProtocol", err)
		}
	case <-time.After(patience):
		t.Fatal("the worker accepted it")
	}
}

func TestWorkerRejectsWindowOverflow(t *testing.T) {
	d := newStreamDecoder()
	conn, done := rawWorker(t, d)
	if _, err := conn.Write(openStreamMsg(1)); err != nil {
		t.Fatal(err)
	}
	full := streamMsg(msgStreamData, 1, make([]byte, MaxStreamChunkBytes)...)
	for range StreamWindowBytes / MaxStreamChunkBytes {
		if _, err := conn.Write(full); err != nil {
			t.Fatalf("a full window was refused: %v", err)
		}
	}
	// Reading makes room, but the host has not been told of it.
	if _, err := io.ReadFull(d.reader(t), make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write(streamMsg(msgStreamData, 1, 0))
	wantProtocolError(t, done)
}

func TestWorkerStreamWrapsAround(t *testing.T) {
	w := newWorkerStream(1)
	// Leave five bytes before the end of the ring, then store ten.
	if !w.put(make([]byte, StreamWindowBytes-5)) {
		t.Fatal("refused")
	}
	if _, err := io.ReadFull(w, make([]byte, StreamWindowBytes-5)); err != nil {
		t.Fatal(err)
	}
	w.acknowledge()
	if !w.put([]byte("0123456789")) {
		t.Fatal("refused")
	}
	w.end()
	if got, err := io.ReadAll(w); string(got) != "0123456789" || err != nil {
		t.Fatalf("read %q, %v", got, err)
	}
}

func TestWorkerRejectsMalformedStreamMessages(t *testing.T) {
	negative := openStreamMsg(1)
	negative[5+16] = 0x80 // the sign bit of MaxPixels
	for name, msgs := range map[string][][]byte{
		"empty data":     {openStreamMsg(1), streamMsg(msgStreamData, 1)},
		"large data":     {openStreamMsg(1), streamMsg(msgStreamData, 1, make([]byte, MaxStreamChunkBytes+1)...)},
		"short data":     {{0, 0, 0, 3, msgStreamData, 0, 0}},
		"data after end": {openStreamMsg(1), streamMsg(msgStreamEnd, 1), streamMsg(msgStreamData, 1, 0)},
		"long end":       {openStreamMsg(1), streamMsg(msgStreamEnd, 1, 0)},
		"short open":     {streamMsg(msgOpenStream, 1, make([]byte, 15)...)},
		"negative limit": {negative},
		"unknown flag":   {streamMsg(msgOpenStream, 1, append(make([]byte, 16), 2)...)},
		"long open":      {streamMsg(msgOpenStream, 1, make([]byte, 18)...)},
	} {
		t.Run(name, func(t *testing.T) {
			conn, done := rawWorker(t, newStreamDecoder())
			for _, m := range msgs {
				_, _ = conn.Write(m)
			}
			wantProtocolError(t, done)
		})
	}
}

// Data that names another stream is dropped, not mixed into the current one.
func TestWorkerDropsStaleData(t *testing.T) {
	d := newStreamDecoder()
	conn, _ := rawWorker(t, d)
	for _, m := range [][]byte{
		streamMsg(msgStreamData, 1, 'a'), openStreamMsg(1), openStreamMsg(2),
		streamMsg(msgStreamData, 1, 'b'), streamMsg(msgStreamEnd, 1),
		streamMsg(msgStreamData, 2, 'c'), streamMsg(msgStreamEnd, 2),
	} {
		if _, err := conn.Write(m); err != nil {
			t.Fatal(err)
		}
	}
	d.reader(t)
	got := make(chan []byte, 1)
	r := d.reader(t)
	go func() { b, _ := io.ReadAll(r); got <- b }()
	select {
	case b := <-got:
		if string(b) != "c" {
			t.Fatalf("read %q", b)
		}
	case <-time.After(patience):
		t.Fatal("the stream did not end")
	}
}

func ackMsg(gen, consumed uint64) []byte {
	return streamMsg(msgStreamAck, gen, binary.BigEndian.AppendUint64(nil, consumed)...)
}

// ackRig is a client that sent 100 bytes on stream 2; stream 1 was replaced
// and generation 3 was never a stream.
func ackRig(t *testing.T) (*Client, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	go func() { _, _ = io.Copy(io.Discard, b) }()
	c := NewClientWithGen(a, nil, nil)
	openStream(t, c)
	s := openStream(t, c)
	if _, err := s.Write(patient(t), make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if err := c.Seek(0); err != nil {
		t.Fatal(err)
	}
	return c, b
}

func TestClientRejectsBadAck(t *testing.T) {
	for name, msgs := range map[string][][]byte{
		"backwards":         {ackMsg(2, 50), ackMsg(2, 49)},
		"more than sent":    {ackMsg(2, 101)},
		"never opened":      {ackMsg(3, 0)},
		"not yet opened":    {ackMsg(4, 0)},
		"generation zero":   {ackMsg(0, 0)},
		"short":             {{0, 0, 0, 3, msgStreamAck, 0, 0}},
		"long":              {streamMsg(msgStreamAck, 2, make([]byte, 9)...)},
		"announced as huge": {{0xff, 0xff, 0xff, 0xff, msgStreamAck}},
	} {
		t.Run(name, func(t *testing.T) {
			c, conn := ackRig(t)
			for _, m := range msgs {
				_, _ = conn.Write(m)
			}
			waitDead(t, c)
			if !errors.Is(c.Err(), ErrProtocol) {
				t.Fatalf("Err = %v", c.Err())
			}
		})
	}
}

func TestClientAcceptsGoodAndSupersededAcks(t *testing.T) {
	c, conn := ackRig(t)
	for _, m := range [][]byte{ackMsg(2, 50), ackMsg(1, 1<<40), ackMsg(2, 50), ackMsg(2, 100)} {
		if _, err := conn.Write(m); err != nil {
			t.Fatal(err)
		}
	}
	// The last message is read before this returns, since a pipe has no buffer.
	if _, err := conn.Write(ackMsg(1, 0)); err != nil || c.Err() != nil {
		t.Fatalf("%v, %v", err, c.Err())
	}
}

// The client remembers a bounded number of old streams. One it has forgotten
// counts as superseded.
func TestClientForgetsOldStreams(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	go func() { _, _ = io.Copy(io.Discard, b) }()
	c := NewClientWithGen(a, nil, nil)
	for range 10 * maxPastStreams {
		openStream(t, c)
	}
	if n := len(c.pastStreams); n > maxPastStreams {
		t.Fatalf("remembers %d streams", n)
	}
	for range 2 {
		if _, err := b.Write(ackMsg(1, 5)); err != nil || c.Err() != nil {
			t.Fatalf("%v, %v", err, c.Err())
		}
	}
}
