// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

package mediabox

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// reusingDecoder simulates a worker decoder (such as ntcamera's) that decodes
// every frame into one reused RGBA buffer and advances Position on each tick.
type reusingDecoder struct {
	w, h       int
	buf        []byte
	pos        time.Duration
	advancePos bool
	loaded     chan struct{}
	marker     byte
}

func newReusingDecoder(w, h int, advancePos bool) *reusingDecoder {
	buf := make([]byte, w*h*4)
	for i := range buf {
		buf[i] = byte(i)
	}
	return &reusingDecoder{
		w:          w,
		h:          h,
		buf:        buf,
		advancePos: advancePos,
		loaded:     make(chan struct{}),
	}
}

func (d *reusingDecoder) Load(OpenRequest) error {
	close(d.loaded)
	return nil
}

func (d *reusingDecoder) Play() error                      { return nil }
func (d *reusingDecoder) Pause() error                     { return nil }
func (d *reusingDecoder) Seek(time.Duration) error         { return nil }
func (d *reusingDecoder) SelectTrack(string, string) error { return nil }
func (d *reusingDecoder) SetCaptionOverlay(bool) error     { return nil }
func (d *reusingDecoder) Close() error                     { return nil }

func (d *reusingDecoder) Status() (Status, error) {
	if d.advancePos {
		d.pos += serveInterval
	}
	return Status{
		State:    Playing,
		Position: d.pos,
		Duration: time.Hour,
	}, nil
}

func (d *reusingDecoder) Frame(w, h int) ([]byte, int, int, error) {
	d.marker++
	d.buf[0] = d.marker
	d.buf[len(d.buf)-1] = d.marker
	return d.buf, d.w, d.h, nil
}

// serveBenchConn feeds an initial command stream to Serve, blocks further reads
// until stop is closed, and parses outbound wire messages without allocating,
// signaling frameDone whenever a complete msgFrame has been written.
type serveBenchConn struct {
	cmds      []byte
	readOff   int
	stop      chan struct{}
	frameDone chan struct{}

	// Outbound wire parser state (touched only by Serve's writer goroutine).
	hdr       [5]byte
	hdrHave   int
	bodyRem   uint32
	curType   byte
	fhead     [frameHeader]byte
	fheadHave int
	firstPix  byte
	sawFirst  bool
	lastPix   byte

	framesWritten uint64
	lastW, lastH  uint32
}

func newServeBenchConn(w, h int) *serveBenchConn {
	var stream bytes.Buffer
	_ = writeMsg(&stream, msgHello, []byte("video"))
	var rbuf [8]byte
	binary.BigEndian.PutUint32(rbuf[:4], uint32(w))
	binary.BigEndian.PutUint32(rbuf[4:8], uint32(h))
	_ = writeMsg(&stream, msgResize, rbuf[:])
	_ = writeMsg(&stream, msgOpen, encodeOpen(1, OpenRequest{Name: "clip.mp4", Autoplay: true}))
	return &serveBenchConn{
		cmds:      stream.Bytes(),
		stop:      make(chan struct{}),
		frameDone: make(chan struct{}, 1),
	}
}

func (c *serveBenchConn) Read(p []byte) (int, error) {
	if c.readOff < len(c.cmds) {
		n := copy(p, c.cmds[c.readOff:])
		c.readOff += n
		return n, nil
	}
	<-c.stop
	return 0, io.EOF
}

func (c *serveBenchConn) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if c.hdrHave < len(c.hdr) {
			n := copy(c.hdr[c.hdrHave:], p)
			c.hdrHave += n
			p = p[n:]
			if c.hdrHave < len(c.hdr) {
				continue
			}
			msgLen := binary.BigEndian.Uint32(c.hdr[:4])
			c.curType = c.hdr[4]
			c.bodyRem = msgLen - 1
			c.fheadHave = 0
			c.sawFirst = false
		}
		if c.bodyRem == 0 {
			c.finishMessage()
			continue
		}
		take := len(p)
		if uint32(take) > c.bodyRem {
			take = int(c.bodyRem)
		}
		chunk := p[:take]
		p = p[take:]
		c.bodyRem -= uint32(take)

		if c.curType == msgFrame {
			if c.fheadHave < frameHeader {
				n := copy(c.fhead[c.fheadHave:], chunk)
				c.fheadHave += n
				chunk = chunk[n:]
			}
			if len(chunk) > 0 {
				if !c.sawFirst {
					c.firstPix = chunk[0]
					c.sawFirst = true
				}
				c.lastPix = chunk[len(chunk)-1]
			}
		}
		if c.bodyRem == 0 {
			c.finishMessage()
		}
	}
	return total, nil
}

func (c *serveBenchConn) finishMessage() {
	typ := c.curType
	c.hdrHave = 0
	if typ == msgFrame {
		c.framesWritten++
		c.lastW = binary.BigEndian.Uint32(c.fhead[16:20])
		c.lastH = binary.BigEndian.Uint32(c.fhead[20:24])
		c.frameDone <- struct{}{}
	}
}

func measureBytesPerRun(runs int, fn func()) uint64 {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	fn()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

func TestServeFrameReusesMemory(t *testing.T) {
	const (
		w    = 720
		h    = 1280
		runs = 20
	)
	for _, tc := range []struct {
		name       string
		advancePos bool
	}{
		{"frame_only", false},
		{"status_and_frame", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := newReusingDecoder(w, h, tc.advancePos)
			conn := newServeBenchConn(w, h)
			ticks := make(chan time.Time)
			serveDone := make(chan error, 1)
			go func() {
				serveDone <- serve(conn, func(kind string) (Decoder, error) {
					return dec, nil
				}, ticks)
			}()
			t.Cleanup(func() {
				select {
				case <-conn.stop:
				default:
					close(conn.stop)
				}
				if err := <-serveDone; !errors.Is(err, io.EOF) {
					t.Errorf("serve exited with %v, want io.EOF", err)
				}
			})

			<-dec.loaded
			now := time.Now()
			step := func() {
				ticks <- now
				<-conn.frameDone
			}
			// Warm up initial status emission.
			step()
			if conn.lastW != w || conn.lastH != h || conn.firstPix != dec.marker || conn.lastPix != dec.marker {
				t.Fatalf("unexpected frame output: %dx%d first=%d last=%d want marker=%d",
					conn.lastW, conn.lastH, conn.firstPix, conn.lastPix, dec.marker)
			}

			allocs := testing.AllocsPerRun(runs, step)
			bytesPerFrame := measureBytesPerRun(runs, step)
			if allocs != 0 || bytesPerFrame != 0 {
				t.Fatalf("Serve allocated %.1f allocs/frame (%d B/frame) for a %dx%d frame (%d pixel bytes); want 0 allocs and 0 B",
					allocs, bytesPerFrame, w, h, w*h*4)
			}
		})
	}

	t.Run("public_Serve", func(t *testing.T) {
		const liveRuns = 4
		dec := newReusingDecoder(w, h, true)
		conn := newServeBenchConn(w, h)
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- Serve(conn, func(kind string) (Decoder, error) {
				return dec, nil
			})
		}()
		t.Cleanup(func() {
			select {
			case <-conn.stop:
			default:
				close(conn.stop)
			}
			if err := <-serveDone; !errors.Is(err, io.EOF) {
				t.Errorf("Serve exited with %v, want io.EOF", err)
			}
		})

		<-dec.loaded
		step := func() { <-conn.frameDone }
		step() // warm up first status/frame tick
		allocs := testing.AllocsPerRun(liveRuns, step)
		bytesPerFrame := measureBytesPerRun(liveRuns, step)
		if allocs != 0 || bytesPerFrame != 0 {
			t.Fatalf("public Serve allocated %.1f allocs/frame (%d B/frame) for a %dx%d frame (%d pixel bytes); want 0 allocs and 0 B",
				allocs, bytesPerFrame, w, h, w*h*4)
		}
	})
}

func benchmarkServeFrame(b *testing.B, w, h int) {
	dec := newReusingDecoder(w, h, true)
	conn := newServeBenchConn(w, h)
	ticks := make(chan time.Time)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serve(conn, func(kind string) (Decoder, error) {
			return dec, nil
		}, ticks)
	}()
	defer func() {
		close(conn.stop)
		if err := <-serveDone; !errors.Is(err, io.EOF) {
			b.Errorf("serve exited with %v, want io.EOF", err)
		}
	}()

	<-dec.loaded
	now := time.Now()
	ticks <- now
	<-conn.frameDone

	b.SetBytes(int64(5 + frameHeader + w*h*4))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ticks <- now
		<-conn.frameDone
	}
	b.StopTimer()
}

func BenchmarkServeFrame720x1280(b *testing.B)  { benchmarkServeFrame(b, 720, 1280) }
func BenchmarkServeFrame1920x1080(b *testing.B) { benchmarkServeFrame(b, 1920, 1080) }

// fakeClientFrameConn replays one pre-encoded msgFrame per granted token without
// allocating, allowing Client.read to be benchmarked and allocation-tested in isolation.
type fakeClientFrameConn struct {
	wire   []byte
	off    int
	tokens chan struct{}
	closed atomic.Bool
	done   chan struct{}
}

func newFakeClientFrameConn(w, h int) *fakeClientFrameConn {
	pix := make([]byte, w*h*4)
	for i := range pix {
		pix[i] = byte(i)
	}
	return &fakeClientFrameConn{
		wire:   frameMsg(1, 1, uint32(w), uint32(h), pix),
		tokens: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
}

func (c *fakeClientFrameConn) Read(p []byte) (int, error) {
	if c.off == 0 {
		select {
		case <-c.tokens:
		case <-c.done:
			return 0, io.EOF
		}
	}
	n := copy(p, c.wire[c.off:])
	c.off += n
	if c.off == len(c.wire) {
		c.off = 0
	}
	return n, nil
}

func (c *fakeClientFrameConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func (c *fakeClientFrameConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.done)
	}
	return nil
}

func benchmarkClientReadOwned(b *testing.B, w, h int) {
	conn := newFakeClientFrameConn(w, h)
	delivered := make(chan struct{}, 1)
	client := NewClient(conn, nil, func(img *image.RGBA) {
		if len(img.Pix) != w*h*4 {
			panic("bad frame length")
		}
		delivered <- struct{}{}
	})
	defer func() { _ = client.Close() }()
	if err := client.Resize(w, h); err != nil {
		b.Fatal(err)
	}

	conn.tokens <- struct{}{}
	<-delivered

	b.SetBytes(int64(5 + frameHeader + w*h*4))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conn.tokens <- struct{}{}
		<-delivered
	}
	b.StopTimer()
}

func BenchmarkClientReadOwned720x1280(b *testing.B)  { benchmarkClientReadOwned(b, 720, 1280) }
func BenchmarkClientReadOwned1920x1080(b *testing.B) { benchmarkClientReadOwned(b, 1920, 1080) }
