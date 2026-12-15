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
	"weak"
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

// maxBackgroundBytesPerFrame bounds process-wide runtime.MemStats.TotalAlloc
// noise (for example from -race or background runtime housekeeping) per frame
// while remaining more than three orders of magnitude below a 3.7 MB frame.
const maxBackgroundBytesPerFrame = 1024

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

func assertNoFrameAlloc(t *testing.T, label string, runs, frameBytes int, step func()) {
	t.Helper()
	allocs := testing.AllocsPerRun(runs, step)
	bytesPerFrame := measureBytesPerRun(runs, step)
	t.Logf("%s: %.1f allocs/frame, %d B/frame (frame payload %d B)", label, allocs, bytesPerFrame, frameBytes)
	if allocs != 0 {
		t.Fatalf("%s allocated %.1f allocs/frame (%d B/frame); want 0 allocs", label, allocs, bytesPerFrame)
	}
	if bytesPerFrame > maxBackgroundBytesPerFrame {
		t.Fatalf("%s allocated %d B/frame (limit %d B/frame for a %d B frame)",
			label, bytesPerFrame, maxBackgroundBytesPerFrame, frameBytes)
	}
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

			assertNoFrameAlloc(t, "Serve/"+tc.name, runs, w*h*4, step)
		})
	}

	t.Run("public_Serve", func(t *testing.T) {
		const liveRuns = 8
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
		assertNoFrameAlloc(t, "Serve/public", liveRuns, w*h*4, step)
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

func benchmarkClientReadLent(b *testing.B, w, h int) {
	conn := newFakeClientFrameConn(w, h)
	delivered := make(chan struct{}, 1)
	client := NewClientWithOptions(conn, ClientOptions{
		LendFrames: true,
		OnFrame: func(f Frame) {
			if len(f.Image.Pix) != w*h*4 {
				panic("bad frame length")
			}
			delivered <- struct{}{}
		},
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

func BenchmarkClientReadLent720x1280(b *testing.B)  { benchmarkClientReadLent(b, 720, 1280) }
func BenchmarkClientReadLent1920x1080(b *testing.B) { benchmarkClientReadLent(b, 1920, 1080) }

func TestClientLentFrameReusesMemory(t *testing.T) {
	const (
		w    = 720
		h    = 1280
		runs = 20
	)
	conn := newFakeClientFrameConn(w, h)
	delivered := make(chan struct{}, 1)
	client := NewClientWithOptions(conn, ClientOptions{
		LendFrames: true,
		OnFrame: func(f Frame) {
			if f.Image.Bounds() != image.Rect(0, 0, w, h) || f.Image.Stride != w*4 || len(f.Image.Pix) != w*h*4 {
				panic("unexpected lent frame geometry")
			}
			delivered <- struct{}{}
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Resize(w, h); err != nil {
		t.Fatal(err)
	}

	step := func() {
		conn.tokens <- struct{}{}
		<-delivered
	}
	// First frame allocates the reusable backing buffer.
	step()

	assertNoFrameAlloc(t, "Client/lent", runs, w*h*4, step)
}

func TestClientLentFrameGrowthShrinkValidationAndClose(t *testing.T) {
	a, b := io.Pipe()
	// Bidirectional fake connection: Client reads from a (fed by bw) and writes control frames to io.Discard.
	conn := &struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: a,
		Writer: io.Discard,
		Closer: a,
	}
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})

	type observed struct {
		gen, seq uint64
		rect     image.Rectangle
		stride   int
		pixLen   int
		pixCap   int
		pixPtr   *byte
		imgPtr   *image.RGBA
		copyPix  []byte
	}
	got := make(chan observed, 1)
	client := NewClientWithOptions(conn, ClientOptions{
		LendFrames: true,
		OnFrame: func(f Frame) {
			cp := make([]byte, len(f.Image.Pix))
			copy(cp, f.Image.Pix)
			got <- observed{
				gen:     f.Gen,
				seq:     f.Seq,
				rect:    f.Image.Bounds(),
				stride:  f.Image.Stride,
				pixLen:  len(f.Image.Pix),
				pixCap:  cap(f.Image.Pix),
				pixPtr:  &f.Image.Pix[0],
				imgPtr:  f.Image,
				copyPix: cp,
			}
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	send := func(w, h int, fill byte, seq uint64) observed {
		t.Helper()
		pix := bytes.Repeat([]byte{fill, fill + 1, fill + 2, 255}, w*h)
		msg := frameMsg(1, seq, uint32(w), uint32(h), pix)
		go func() { _, _ = b.Write(msg) }()
		select {
		case obs := <-got:
			if !bytes.Equal(obs.copyPix, pix) {
				t.Fatalf("seq %d: pixel mismatch", seq)
			}
			return obs
		case <-time.After(2 * time.Second):
			t.Fatalf("seq %d: timed out waiting for %dx%d frame", seq, w, h)
			return observed{}
		}
	}

	// 1. Initial 2x2 box and two 2x2 frames: second frame must reuse the same backing memory and image header.
	if err := client.Resize(2, 2); err != nil {
		t.Fatal(err)
	}
	f1 := send(2, 2, 10, 1)
	f2 := send(2, 2, 20, 2)
	if f1.pixPtr != f2.pixPtr || f1.imgPtr != f2.imgPtr {
		t.Fatalf("lent 2x2 frames did not reuse memory: pix %p vs %p, img %p vs %p", f1.pixPtr, f2.pixPtr, f1.imgPtr, f2.imgPtr)
	}

	// 2. Resize to a larger 8x6 box and send a frame that grows past the 2x2 buffer.
	if err := client.Resize(8, 6); err != nil {
		t.Fatal(err)
	}
	f3 := send(8, 6, 30, 3)
	if f3.rect != image.Rect(0, 0, 8, 6) || f3.stride != 8*4 || f3.pixLen != 8*6*4 || f3.pixCap != 8*6*4 {
		t.Fatalf("grown frame geometry = rect %v stride %d len %d cap %d", f3.rect, f3.stride, f3.pixLen, f3.pixCap)
	}

	// 3. Smaller 3x2 frame after the larger 8x6 frame: reuses the 8x6 buffer's base address with tight len/cap/stride.
	f4 := send(3, 2, 40, 4)
	if f4.rect != image.Rect(0, 0, 3, 2) || f4.stride != 3*4 || f4.pixLen != 3*2*4 || f4.pixCap != 3*2*4 {
		t.Fatalf("smaller frame geometry = rect %v stride %d len %d cap %d", f4.rect, f4.stride, f4.pixLen, f4.pixCap)
	}
	if f4.pixPtr != f3.pixPtr {
		t.Fatalf("smaller frame allocated new buffer %p instead of reusing %p", f4.pixPtr, f3.pixPtr)
	}

	// 4. Shrink Resize and Stop retain the high-water buffer for subsequent frames.
	if err := client.Resize(2, 2); err != nil {
		t.Fatal(err)
	}
	if err := client.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := client.Open("next.mp4"); err != nil {
		t.Fatal(err)
	}
	if err := client.Resize(8, 6); err != nil {
		t.Fatal(err)
	}
	f5 := send(8, 6, 50, 5)
	if f5.pixPtr != f3.pixPtr {
		t.Fatalf("after shrink Resize and Stop, 8x6 reallocated %p instead of reusing %p", f5.pixPtr, f3.pixPtr)
	}

	// 5. Resize up to 2048x2048 (16 MiB allowed), then send a header that fails validation
	// (2048x2048 dimensions with a mismatched byte length n). No 16 MiB buffer growth may occur,
	// and connection termination drops the retained frame buffer.
	if err := client.Resize(2048, 2048); err != nil {
		t.Fatal(err)
	}
	badMsg := frameMsg(1, 6, 2048, 2048, make([]byte, 32)) // header lies: 2048*2048*4 != 32
	var memBefore, memAfter runtime.MemStats
	runtime.ReadMemStats(&memBefore)
	go func() { _, _ = b.Write(badMsg) }()
	waitDead(t, client)
	runtime.ReadMemStats(&memAfter)
	if !errors.Is(client.Err(), ErrProtocol) {
		t.Fatalf("client.Err() = %v, want ErrProtocol", client.Err())
	}
	if allocDelta := memAfter.TotalAlloc - memBefore.TotalAlloc; allocDelta > 64<<10 {
		t.Fatalf("invalid 2048x2048 header grew memory by %d bytes before failing validation", allocDelta)
	}
	if client.frameBuf != nil || client.frameImg.Pix != nil {
		t.Fatal("terminated lent-frame Client retained frameBuf")
	}
	select {
	case extra := <-got:
		t.Fatalf("invalid frame was delivered: %+v", extra)
	default:
	}
}

func TestOwnedConstructorsDeliverDistinctFrames(t *testing.T) {
	constructors := []struct {
		name string
		make func(conn io.ReadWriteCloser, onFrame func(*image.RGBA)) *Client
	}{
		{
			name: "NewClient",
			make: func(conn io.ReadWriteCloser, onFrame func(*image.RGBA)) *Client {
				return NewClient(conn, nil, onFrame)
			},
		},
		{
			name: "NewClientWithGen",
			make: func(conn io.ReadWriteCloser, onFrame func(*image.RGBA)) *Client {
				return NewClientWithGen(conn, nil, func(f Frame) { onFrame(f.Image) })
			},
		},
		{
			name: "NewClientWithKill",
			make: func(conn io.ReadWriteCloser, onFrame func(*image.RGBA)) *Client {
				return NewClientWithKill(conn, nil, func(f Frame) { onFrame(f.Image) }, nil)
			},
		},
		{
			name: "NewClientWithOptions_LendFramesFalse",
			make: func(conn io.ReadWriteCloser, onFrame func(*image.RGBA)) *Client {
				return NewClientWithOptions(conn, ClientOptions{
					LendFrames: false,
					OnFrame:    func(f Frame) { onFrame(f.Image) },
				})
			},
		},
	}

	for _, tc := range constructors {
		t.Run(tc.name, func(t *testing.T) {
			conn := newFakeClientFrameConn(4, 4)
			imgs := make(chan *image.RGBA, 2)
			c := tc.make(conn, func(img *image.RGBA) { imgs <- img })
			t.Cleanup(func() { _ = c.Close() })
			if err := c.Resize(4, 4); err != nil {
				t.Fatal(err)
			}
			conn.tokens <- struct{}{}
			img1 := <-imgs
			img1.Pix[0] = 0xaa

			conn.tokens <- struct{}{}
			img2 := <-imgs

			if img1 == img2 || &img1.Pix[0] == &img2.Pix[0] {
				t.Fatalf("%s shared memory across consecutive frames", tc.name)
			}
			if img1.Pix[0] != 0xaa || img2.Pix[0] == 0xaa {
				t.Fatalf("%s overwrote earlier frame pixel: img1=%#x img2=%#x", tc.name, img1.Pix[0], img2.Pix[0])
			}
		})
	}
}

func TestClientLentFrameCallbackCopyUnderRace(t *testing.T) {
	const (
		w      = 64
		h      = 48
		frames = 64
	)
	a, b := io.Pipe()
	conn := &struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: a,
		Writer: io.Discard,
		Closer: a,
	}
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})

	type copiedFrame struct {
		seq uint64
		w   int
		h   int
		pix []byte
	}
	out := make(chan copiedFrame, 8)
	client := NewClientWithOptions(conn, ClientOptions{
		LendFrames: true,
		OnFrame: func(f Frame) {
			// Copy out of the lent frame synchronously before returning; the consumer
			// reads the copy concurrently while Client.read overwrites frameBuf with the next frame.
			cp := make([]byte, len(f.Image.Pix))
			copy(cp, f.Image.Pix)
			out <- copiedFrame{
				seq: f.Seq,
				w:   f.Image.Bounds().Dx(),
				h:   f.Image.Bounds().Dy(),
				pix: cp,
			}
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Resize(w, h); err != nil {
		t.Fatal(err)
	}

	go func() {
		pix := make([]byte, w*h*4)
		for seq := uint64(1); seq <= frames; seq++ {
			for i := range pix {
				pix[i] = byte(seq) + byte(i&3)
			}
			if _, err := b.Write(frameMsg(1, seq, w, h, pix)); err != nil {
				return
			}
		}
	}()

	for wantSeq := uint64(1); wantSeq <= frames; wantSeq++ {
		select {
		case cf := <-out:
			if cf.seq != wantSeq || cf.w != w || cf.h != h || len(cf.pix) != w*h*4 {
				t.Fatalf("frame %d: got seq=%d %dx%d len=%d", wantSeq, cf.seq, cf.w, cf.h, len(cf.pix))
			}
			for i, v := range cf.pix {
				if want := byte(wantSeq) + byte(i&3); v != want {
					t.Fatalf("frame %d byte %d = %d, want %d", wantSeq, i, v, want)
				}
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out at frame %d", wantSeq)
		}
	}
}

func TestClientLentFrameGrowthDropsPreviousBufferWhileStalled(t *testing.T) {
	a, b := io.Pipe()
	conn := &struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: a,
		Writer: io.Discard,
		Closer: a,
	}
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})

	var prevBuf weak.Pointer[byte]
	delivered := make(chan struct{}, 1)
	client := NewClientWithOptions(conn, ClientOptions{
		LendFrames: true,
		OnFrame: func(f Frame) {
			prevBuf = weak.Make(&f.Image.Pix[0])
			delivered <- struct{}{}
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Resize(1024, 512); err != nil {
		t.Fatal(err)
	}

	// Deliver an initial 512x512 (1 MiB) frame so client.frameBuf and client.frameImg reference it.
	func() {
		first := frameMsg(1, 1, 512, 512, make([]byte, 512*512*4))
		if _, err := b.Write(first); err != nil {
			t.Fatal(err)
		}
	}()
	<-delivered

	// Now send a valid larger 1024x512 (2 MiB) frame header plus 4 pixel bytes and stall.
	// Because io.Pipe.Write is synchronous, once b.Write returns, Client.read has already
	// allocated the 2 MiB buffer and is blocked inside io.ReadFull waiting for the rest.
	var partial bytes.Buffer
	const largerBytes = 1024 * 512 * 4
	_ = binary.Write(&partial, binary.BigEndian, uint32(1+frameHeader+largerBytes))
	partial.WriteByte(msgFrame)
	_ = binary.Write(&partial, binary.BigEndian, uint64(1))    // gen
	_ = binary.Write(&partial, binary.BigEndian, uint64(2))    // seq
	_ = binary.Write(&partial, binary.BigEndian, uint32(1024)) // w
	_ = binary.Write(&partial, binary.BigEndian, uint32(512))  // h
	partial.Write([]byte{1, 2, 3, 4})
	if _, err := b.Write(partial.Bytes()); err != nil {
		t.Fatal(err)
	}

	// While stalled mid-frame on the 2 MiB read, the previous 1 MiB buffer must not remain reachable.
	for range 4 {
		runtime.GC()
		if prevBuf.Value() == nil {
			break
		}
	}
	if prevBuf.Value() != nil {
		t.Fatal("previous lent-frame buffer remained reachable while stalled reading a larger frame")
	}
}
