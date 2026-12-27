// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"sync"
)

// Bounds of a byte stream (Client.OpenStream).
const (
	MaxStreamChunkBytes = 16 << 10 // media bytes in one message; small, so commands never wait long behind one
	StreamWindowBytes   = 4 << 20  // sent and not yet acknowledged
)

// maxPastStreams is how many replaced streams a Client can still tell from
// ones that never existed.
const maxPastStreams = 64

// ErrStreamClosed reports a stream that has ended or that another open or
// Stop has replaced.
var ErrStreamClosed = errors.New("ntmediabox: stream closed")

var errNoStreams = errors.New("this media decoder does not play streams")

// StreamRequest configures a byte stream.
type StreamRequest struct {
	Limits Limits // MaxFileBytes is ignored: a stream has no size

	// Live says the bytes are a live feed: a decoder that knows how keeps to
	// the newest picture and sound instead of playing everything. A decoder may
	// ignore it.
	Live bool
}

// StreamDecoder is an optional interface for a Decoder that can play bytes as
// they arrive instead of a file. Like Load, LoadStream replaces the current
// media and leaves it paused.
//
// r returns io.EOF after Stream.End, and ErrStreamClosed once the stream is
// replaced or the connection ends. LoadStream must not wait for r before it
// returns: until then Serve acknowledges nothing, so the host stops sending.
type StreamDecoder interface {
	LoadStream(req StreamRequest, r io.Reader) error
}

// Stream is the host's end of a byte stream. It stays current across Play,
// Pause, Resize and track commands, until the next open or Stop.
type Stream struct {
	c    *Client
	gen  uint64
	wake chan struct{} // capacity 1: the window has opened
	gone chan struct{} // closed when the stream is replaced

	ended bool // guarded by c.wmu, so no data can follow the end

	sent, acked uint64 // guarded by c.smu
}

// OpenStream replaces the current media with a stream of bytes in a container
// the worker recognizes. Status and frames carry the stream's generation. A
// worker whose decoder is not a StreamDecoder reports Failed.
func (c *Client) OpenStream(req StreamRequest) (*Stream, error) {
	s := &Stream{c: c, wake: make(chan struct{}, 1), gone: make(chan struct{})}
	_, err := c.sendGen(msgOpenStream, func(gen uint64) []byte {
		s.gen = gen
		c.replaceStream(s)
		return encodeOpenStream(gen, req)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Gen returns the generation of the OpenStream that made s.
func (s *Stream) Gen() uint64 { return s.gen }

// Write sends p, waiting while StreamWindowBytes are unacknowledged. It
// returns the number of bytes sent, with ErrStreamClosed once the stream has
// ended or been replaced, or ctx's error. It must not be called from more than
// one goroutine at a time, nor from one that has to stay responsive.
func (s *Stream) Write(ctx context.Context, p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n, err := s.reserve(ctx, min(len(p)-written, MaxStreamChunkBytes))
		if err != nil {
			return written, err
		}
		if err := s.send(msgStreamData, p[written:written+n]); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

// End tells the worker that no more bytes follow. What was sent still plays.
func (s *Stream) End() error { return s.send(msgStreamEnd, nil) }

// reserve claims up to n bytes of the window, waiting until there is any.
// They count as sent before they are, so an acknowledgement is never early.
func (s *Stream) reserve(ctx context.Context, n int) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		s.c.smu.Lock()
		n := min(n, StreamWindowBytes-int(s.sent-s.acked))
		s.sent += uint64(n)
		s.c.smu.Unlock()
		if n > 0 {
			return n, nil
		}
		select {
		case <-s.wake:
		case <-s.gone:
			return 0, ErrStreamClosed
		case <-s.c.dead:
			return 0, io.ErrClosedPipe
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// send writes one message unless the stream is over. Streams are replaced
// under the same lock, so nothing of an old one follows a new open.
func (s *Stream) send(typ byte, data []byte) error {
	c := s.c
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.dead:
		return io.ErrClosedPipe
	default:
	}
	select {
	case <-s.gone:
		return ErrStreamClosed
	default:
	}
	if s.ended {
		return ErrStreamClosed
	}
	s.ended = typ == msgStreamEnd
	var gen [8]byte
	binary.BigEndian.PutUint64(gen[:], s.gen)
	return c.sendLocked(typ, gen[:], data)
}

// replaceStream makes s, which may be nil, the current stream. The caller
// holds wmu and is about to send the command that replaces the old one.
func (c *Client) replaceStream(s *Stream) {
	c.smu.Lock()
	defer c.smu.Unlock()
	if old := c.stream; old != nil {
		close(old.gone)
		if len(c.pastStreams) == maxPastStreams {
			c.forgotten = c.pastStreams[0]
			c.pastStreams = slices.Delete(c.pastStreams, 0, 1)
		}
		c.pastStreams = append(c.pastStreams, old.gen)
	}
	c.stream = s
}

// ackStream applies a worker's acknowledgement and reports whether it can be
// true. One for a replaced stream was already on its way, and is ignored.
func (c *Client) ackStream(gen, consumed uint64) bool {
	c.smu.Lock()
	defer c.smu.Unlock()
	if s := c.stream; s != nil && s.gen == gen {
		if consumed < s.acked || consumed > s.sent {
			return false
		}
		s.acked = consumed
		select {
		case s.wake <- struct{}{}:
		default:
		}
		return true
	}
	_, known := c.streamKnownLocked(gen)
	return known
}

// streamKnownLocked reports whether gen is that of a stream this client
// opened, and whether it is the current one. The caller holds smu.
func (c *Client) streamKnownLocked(gen uint64) (current, known bool) {
	if c.stream != nil && c.stream.gen == gen {
		return true, true
	}
	return false, gen != 0 && gen <= c.forgotten || slices.Contains(c.pastStreams, gen)
}

// A msgOpenStream is openStreamBytes long, or one byte longer to carry flags.
const (
	openStreamBytes = 8 + 4 + 4 + 8
	openStreamLive  = 1 << 0
)

func encodeOpenStream(gen uint64, req StreamRequest) []byte {
	buf := make([]byte, 0, openStreamBytes+1)
	buf = binary.BigEndian.AppendUint64(buf, gen)
	buf = binary.BigEndian.AppendUint32(buf, uint32(max(req.Limits.MaxWidth, 0)))
	buf = binary.BigEndian.AppendUint32(buf, uint32(max(req.Limits.MaxHeight, 0)))
	buf = binary.BigEndian.AppendUint64(buf, uint64(max(req.Limits.MaxPixels, 0)))
	var flags byte
	if req.Live {
		flags |= openStreamLive
	}
	if flags != 0 {
		buf = append(buf, flags)
	}
	return buf
}

func parseOpenStream(b []byte) (uint64, StreamRequest, bool) {
	if len(b) != openStreamBytes && len(b) != openStreamBytes+1 {
		return 0, StreamRequest{}, false
	}
	var flags byte
	if len(b) > openStreamBytes {
		flags = b[openStreamBytes]
	}
	if flags&^openStreamLive != 0 {
		return 0, StreamRequest{}, false
	}
	l := Limits{
		MaxWidth:  int(binary.BigEndian.Uint32(b[8:12])),
		MaxHeight: int(binary.BigEndian.Uint32(b[12:16])),
		MaxPixels: int64(binary.BigEndian.Uint64(b[16:24])),
	}
	if l.MaxWidth < 0 || l.MaxHeight < 0 || l.MaxPixels < 0 {
		return 0, StreamRequest{}, false
	}
	return binary.BigEndian.Uint64(b[:8]), StreamRequest{Limits: l, Live: flags&openStreamLive != 0}, true
}

// workerStream is the worker's end. Serve's reader puts bytes in and never
// waits, and the decoder reads them out on a goroutine of its own. The host's
// window bounds what it holds.
type workerStream struct {
	gen uint64

	mu       sync.Mutex
	ready    sync.Cond
	ring     []byte // StreamWindowBytes, however small the messages are
	start    int
	held     int
	consumed uint64
	acked    uint64 // the last count sent to the host
	ended    bool
	closed   bool
}

func newWorkerStream(gen uint64) *workerStream {
	w := &workerStream{gen: gen, ring: make([]byte, StreamWindowBytes)}
	w.ready.L = &w.mu
	return w
}

// receive handles msgStreamData and msgStreamEnd and reports whether the host
// was allowed to send it. w is the stream opened last, or nil; a message for
// another one was sent before the host knew, and is dropped.
func (w *workerStream) receive(typ byte, body []byte) bool {
	if len(body) < 8 {
		return false
	}
	gen, data := binary.BigEndian.Uint64(body[:8]), body[8:]
	if typ == msgStreamEnd && len(data) != 0 || typ == msgStreamData && (len(data) < 1 || len(data) > MaxStreamChunkBytes) {
		return false
	}
	if w == nil || w.gen != gen {
		return true
	}
	if typ == msgStreamEnd {
		w.end()
		return true
	}
	return w.put(data)
}

func (w *workerStream) put(p []byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return true
	}
	// Read but not acknowledged still counts: the host cannot know of it.
	if w.ended || w.consumed-w.acked+uint64(w.held+len(p)) > StreamWindowBytes {
		return false
	}
	at := (w.start + w.held) % len(w.ring)
	n := copy(w.ring[at:], p)
	copy(w.ring, p[n:])
	w.held += len(p)
	w.ready.Signal()
	return true
}

func (w *workerStream) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ended = true
	w.ready.Broadcast()
}

// close makes Read fail at once. It accepts a nil w.
func (w *workerStream) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.ring, w.held = nil, 0
	w.ready.Broadcast()
}

func (w *workerStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.held == 0 && !w.ended && !w.closed {
		w.ready.Wait()
	}
	switch {
	case w.closed:
		return 0, ErrStreamClosed
	case w.held == 0:
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), w.held)], w.ring[w.start:])
	w.start = (w.start + n) % len(w.ring)
	w.held -= n
	w.consumed += uint64(n)
	return n, nil
}

// acknowledge returns the bytes read so far, and whether that is news to the
// host. The caller sends it.
func (w *workerStream) acknowledge() (consumed uint64, news bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	news = w.consumed != w.acked
	w.acked = w.consumed
	return w.consumed, news
}
