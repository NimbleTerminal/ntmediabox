// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: MIT

// Package mediabox defines the pure-Go wire protocols, hostile-peer bounds
// checks, and client/server types for communicating with sandboxed media and
// document workers.
//
// The host process treats the worker as hostile: every control message length
// and frame dimension is validated before memory is allocated, and any protocol
// violation terminates the connection.
package mediabox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// MaxFrameSide bounds a video frame's width and height in pixels.
const MaxFrameSide = 4096

// Wire bounds of the streaming media protocol. They are exported so hosts,
// workers in other languages, and SECURITY.md can cite the enforced values.
const (
	MaxControlBytes     = 32 << 10      // largest non-frame message (type byte + payload)
	FrameHeaderBytes    = 8 + 8 + 4 + 4 // gen + seq + width + height before a frame's pixels
	MaxCaptions         = 16            // sidecar captions per OpenRequest
	MaxTracks           = 32            // caption tracks per Status
	MaxErrBytes         = 1024          // Status.Err and RenderResponse.Err
	MaxCaptionTextBytes = 4096          // Status.CaptionText
	MaxTrackFieldBytes  = 128           // each Track or Caption label/language/ID/kind
	MaxNameBytes        = 255           // media kind, media filename, caption filename
)

const (
	maxControlLen     = MaxControlBytes // covers the largest Status (21823 bytes)
	frameHeader       = FrameHeaderBytes
	serveInterval     = time.Second / 30
	maxCaptions       = MaxCaptions
	maxTracks         = MaxTracks
	maxErrLen         = MaxErrBytes
	maxCaptionTextLen = MaxCaptionTextBytes
	maxTrackFieldLen  = MaxTrackFieldBytes
	maxNameLen        = MaxNameBytes
)

// Message types on the wire.
const (
	msgHello = iota + 1
	msgOpen
	msgPlay
	msgPause
	msgSeek
	msgResize
	msgClose
	msgStatus
	msgFrame
	msgSelectTrack
	msgCaptionOverlay
)

// Sound of streams, in KindAV sessions only (audio.go). Type 14 is reserved.
const (
	msgAudioState = iota + 12
	msgAudio
)

// Byte-stream messages (stream.go).
const (
	msgOpenStream = iota + 15
	msgStreamData
	msgStreamEnd
	msgStreamAck
)

// OpenRequest bit flags on the wire.
const (
	openFlagAutoplay       = 1 << 0
	openFlagLoop           = 1 << 1
	openFlagCaptionOverlay = 1 << 2
)

// State is what a media decoder is doing.
type State int

const (
	Idle State = iota
	Loading
	Buffering
	Playing
	Paused
	Ended
	Failed
)

// Caption describes a sidecar subtitle file inside the worker's media directory.
type Caption struct {
	Name     string // bare filename inside the worker's media directory
	Label    string
	Language string
	Default  bool
}

// Limits bounds media container metadata and file size inside the worker.
type Limits struct {
	MaxFileBytes        int64
	MaxWidth, MaxHeight int
	MaxPixels           int64
}

// OpenRequest configures a media load inside the worker.
type OpenRequest struct {
	Name           string // bare filename inside the worker's media directory
	Captions       []Caption
	Limits         Limits
	Autoplay       bool
	Loop           bool
	CaptionOverlay bool // true suppresses burned-in subtitles in favor of Status.CaptionText
}

// Track describes an embedded or external subtitle/caption track.
type Track struct {
	ID       string
	Label    string
	Language string
	Kind     string
	Selected bool
}

// Status is a worker's playback report.
type Status struct {
	Gen                uint64
	State              State
	Position, Duration time.Duration
	Err                string
	CaptionText        string
	CaptionTracks      []Track
}

// Frame is a decoded RGBA video frame tagged with the worker's active command generation.
type Frame struct {
	Gen   uint64
	Seq   uint64
	Image *image.RGBA
}

// Decoder is one kind of media decoder running inside the confined worker process.
//
// Frame returns a tightly packed fw×fh RGBA slice (len == fw*fh*4, 1 <= fw <= w,
// 1 <= fh <= h), or a nil slice when there is no new frame to emit. Serve
// writes directly from rgba and has finished reading it before calling Frame or
// any other Decoder method again, so a Decoder may reuse its backing buffer
// across calls.
type Decoder interface {
	Load(req OpenRequest) error
	Play() error
	Pause() error
	Seek(time.Duration) error
	SelectTrack(kind, id string) error
	SetCaptionOverlay(enabled bool) error
	Status() (Status, error)
	Frame(w, h int) (rgba []byte, fw, fh int, err error)
	Close() error
}

// Unloader is an optional interface a Decoder may implement to release media
// resources when Client.Stop (msgClose) is called while keeping the worker
// alive for a subsequent Load. If a Decoder does not implement Unloader, Serve
// falls back to Pause().
type Unloader interface {
	Unload() error
}

// ErrProtocol indicates a wire protocol violation.
var ErrProtocol = errors.New("ntmediabox: protocol violation")

// msgWriter writes length-prefixed wire messages using a small reused header
// buffer so leading headers coalesce into one Write while large payload slices
// (such as decoded RGBA pixels or render payloads) are written directly without
// allocating or copying. A msgWriter is not safe for concurrent use without
// external synchronization.
type msgWriter struct {
	hdr [128]byte
}

func (mw *msgWriter) writeMsg(w io.Writer, typ byte, payload ...[]byte) error {
	n := 1
	for _, p := range payload {
		n += len(p)
	}
	binary.BigEndian.PutUint32(mw.hdr[:4], uint32(n))
	mw.hdr[4] = typ
	used := 5
	i := 0
	for i < len(payload) && used+len(payload[i]) <= len(mw.hdr) {
		used += copy(mw.hdr[used:], payload[i])
		i++
	}
	if _, err := w.Write(mw.hdr[:used]); err != nil {
		return err
	}
	for ; i < len(payload); i++ {
		if len(payload[i]) == 0 {
			continue
		}
		if _, err := w.Write(payload[i]); err != nil {
			return err
		}
	}
	return nil
}

func writeMsg(w io.Writer, typ byte, payload ...[]byte) error {
	var mw msgWriter
	return mw.writeMsg(w, typ, payload...)
}

func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

func truncateUTF8(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	i := maxLen
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func appendStr(buf []byte, s string, maxLen int) []byte {
	s = truncateUTF8(s, maxLen)
	buf = binary.BigEndian.AppendUint16(buf, uint16(len(s)))
	return append(buf, s...)
}

func readStr(b []byte, maxLen int) (string, []byte, bool) {
	if len(b) < 2 {
		return "", nil, false
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	if n > maxLen || len(b) < n {
		return "", nil, false
	}
	return string(b[:n]), b[n:], true
}

// unprintableWorkerErr replaces a worker error string that was non-empty on the
// wire but sanitized to nothing, so a failure never reads as success.
const unprintableWorkerErr = "worker error (unprintable message)"

// sanitizeWorkerString validates that s is UTF-8 and makes it safe to show in a
// terminal. It removes whole escape sequences (CSI, OSC, DCS, SOS, PM, APC and
// nF/two-byte ESC sequences, in both 7-bit and C1 forms), every remaining C0/C1
// control character, DEL, the Unicode line and paragraph separators, and the
// bidirectional marks, embeddings, overrides and isolates. A tab becomes a
// space. '\n' is preserved only when allowNewline is true.
func sanitizeWorkerString(s string, allowNewline bool) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	if s == "" {
		return "", true
	}
	rs := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == 0x1b:
			if i+1 < len(rs) {
				i = skipEscapeSequence(rs, i+1)
			}
		case r == 0x9b: // C1 CSI
			i = skipCSI(rs, i+1)
		case r == 0x90 || r == 0x98 || r == 0x9d || r == 0x9e || r == 0x9f: // C1 DCS, SOS, OSC, PM, APC
			i = skipStringSequence(rs, i+1)
		case r == '\n':
			if allowNewline {
				b.WriteRune(r)
			}
		case r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isStrippedFormatRune(r):
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), true
}

// skipEscapeSequence consumes the sequence introduced by an ESC whose next rune
// is rs[i] and returns the index of the last rune consumed.
func skipEscapeSequence(rs []rune, i int) int {
	switch rs[i] {
	case '[':
		return skipCSI(rs, i+1)
	case ']', 'P', 'X', '^', '_':
		return skipStringSequence(rs, i+1)
	}
	// nF sequences: intermediates 0x20..0x2f followed by one final byte.
	for i < len(rs) && rs[i] >= 0x20 && rs[i] <= 0x2f {
		i++
	}
	if i < len(rs) && rs[i] >= 0x30 && rs[i] <= 0x7e {
		return i
	}
	return i - 1
}

// skipCSI consumes CSI parameter and intermediate bytes starting at rs[i] plus
// the final byte, returning the index of the last rune consumed.
func skipCSI(rs []rune, i int) int {
	for i < len(rs) && rs[i] >= 0x20 && rs[i] <= 0x3f {
		i++
	}
	if i < len(rs) && rs[i] >= 0x40 && rs[i] <= 0x7e {
		return i
	}
	return i - 1
}

// skipStringSequence consumes an OSC/DCS/SOS/PM/APC payload starting at rs[i]
// up to and including its BEL or ST terminator. An unterminated payload is
// dropped only to the end of its line so it cannot swallow later text.
func skipStringSequence(rs []rune, i int) int {
	for ; i < len(rs); i++ {
		switch {
		case rs[i] == 0x07 || rs[i] == 0x9c:
			return i
		case rs[i] == 0x1b && i+1 < len(rs) && rs[i+1] == '\\':
			return i + 1
		case rs[i] == '\n':
			return i - 1
		}
	}
	return i
}

// isStrippedFormatRune reports whether r is a Unicode line/paragraph separator
// or a bidirectional formatting control.
func isStrippedFormatRune(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || r == 0x2028 || r == 0x2029 ||
		(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

func readCleanStr(b []byte, maxLen int, allowNewline bool) (string, []byte, bool) {
	raw, rest, ok := readStr(b, maxLen)
	if !ok {
		return "", nil, false
	}
	clean, ok := sanitizeWorkerString(raw, allowNewline)
	if !ok {
		return "", nil, false
	}
	return clean, rest, true
}

// Client is the host process's end of a media worker connection.
type Client struct {
	conn       io.ReadWriteCloser
	onStatus   func(Status)
	onFrame    func(*image.RGBA)
	onFrameGen func(Frame)
	onKill     func()
	lendFrames bool

	onAudioState func(AudioState)
	onAudio      func(AudioChunk)
	hasAudio     atomic.Bool // the session is of KindAV
	audio        clientAudio // reader goroutine only

	frameBuf []byte     // reader goroutine only; grown to validated w*h*4 when lendFrames is true
	frameImg image.RGBA // reader goroutine only; reused header when lendFrames is true
	dead     chan struct{}
	once     sync.Once

	errMu sync.Mutex
	err   error

	wmu          sync.Mutex
	mw           msgWriter
	writeTimeout time.Duration
	gen          atomic.Uint64
	smu          sync.Mutex
	maxW         int // largest width requested since start; in-flight frames may be smaller, never larger
	maxH         int // largest height requested since start

	// Guarded by smu; replaced only while wmu is held too.
	stream      *Stream  // current, or nil
	pastStreams []uint64 // generations of replaced streams, oldest first
	forgotten   uint64   // generations up to here have left pastStreams
}

// ClientOptions configures a host-side streaming media Client.
type ClientOptions struct {
	// OnStatus is called on the reader goroutine for each validated Status.
	// It may be nil and must not block.
	OnStatus func(Status)

	// OnFrame is called on the reader goroutine for each validated video frame.
	// It may be nil and must not block.
	//
	// When LendFrames is false (the default), OnFrame owns Frame.Image and
	// Frame.Image.Pix and may retain them after returning.
	//
	// When LendFrames is true, Client reuses both the Frame.Image struct and
	// its backing Frame.Image.Pix slice across frames: they are valid only
	// until OnFrame returns, and the caller must not retain or mutate them
	// after OnFrame returns. A caller that needs the pixels past OnFrame must
	// copy Frame.Image.Pix (and any needed bounds metadata) into its own memory
	// before returning.
	OnFrame func(Frame)

	// OnAudioState and OnAudio are called on the reader goroutine, like
	// OnStatus, in KindAV sessions: once for a stream before its first sound,
	// or to say that it has none, and again if its sound ends early. Sound of
	// a stream that has been replaced is not passed on. Times may jump or go
	// back. AudioChunk.Samples is valid only until OnAudio returns.
	OnAudioState func(AudioState)
	OnAudio      func(AudioChunk)

	// OnKill is invoked at most once when Close is called, when an outbound
	// command write fails, or when the reader encounters EOF, an I/O error, or
	// a protocol violation. Unlike OnStatus and OnFrame, OnKill runs on
	// whichever goroutine first terminates the client, so it may execute
	// concurrently with an in-flight OnStatus or OnFrame callback on the
	// reader goroutine.
	//
	// OnKill runs inside the client's shutdown sync.Once before Dead() is
	// closed (and while the write lock is held if triggered by a write error),
	// so it must not wait on Dead() or call Close or any command method on
	// the Client (Err and Gen are safe).
	OnKill func()

	// LendFrames opts into reusing a single pixel buffer and image.RGBA
	// header across frames instead of allocating a fresh *image.RGBA per
	// frame. When true, Frame.Image and Frame.Image.Pix are borrowed and
	// valid only until OnFrame returns.
	LendFrames bool
}

// NewClient starts reading from conn. The callbacks run on the reader goroutine
// and must not block. Each frame is delivered in a fresh *image.RGBA owned by
// the onFrame callback, which may retain it after returning.
func NewClient(conn io.ReadWriteCloser, onStatus func(Status), onFrame func(*image.RGBA)) *Client {
	c := &Client{
		conn:     conn,
		onStatus: onStatus,
		onFrame:  onFrame,
		dead:     make(chan struct{}),
	}
	go c.read()
	return c
}

// NewClientWithGen starts reading from conn and delivers each decoded frame
// together with the worker's active command generation. The callbacks run on
// the reader goroutine and must not block. Each frame is delivered in a fresh
// *image.RGBA owned by the onFrame callback, which may retain Frame.Image after
// returning.
func NewClientWithGen(conn io.ReadWriteCloser, onStatus func(Status), onFrame func(Frame)) *Client {
	return NewClientWithOptions(conn, ClientOptions{
		OnStatus: onStatus,
		OnFrame:  onFrame,
	})
}

// NewClientWithKill starts reading from conn, delivers each decoded frame with
// the worker's active command generation, and invokes onKill when Close is
// called, when an outbound command write fails, or when the reader terminates
// due to EOF, I/O error, or protocol violation. onStatus and onFrame are
// serialized on the reader goroutine and must not block; onKill runs on
// whichever goroutine first terminates the client (potentially concurrently
// with onStatus or onFrame) and must not wait on Dead() or call Close or
// command methods on the Client (see ClientOptions.OnKill). Each frame is
// delivered in a fresh *image.RGBA owned by the onFrame callback, which may
// retain Frame.Image after returning.
func NewClientWithKill(conn io.ReadWriteCloser, onStatus func(Status), onFrame func(Frame), onKill func()) *Client {
	return NewClientWithOptions(conn, ClientOptions{
		OnStatus: onStatus,
		OnFrame:  onFrame,
		OnKill:   onKill,
	})
}

// NewClientWithOptions starts reading from conn with the behavior configured
// by opts. opts.OnStatus and opts.OnFrame are serialized on the reader
// goroutine and must not block; opts.OnKill runs on whichever goroutine first
// terminates the client (potentially concurrently with OnStatus or OnFrame) and
// is subject to the reentrancy rules documented on ClientOptions.OnKill.
//
// When opts.LendFrames is false (the default), each frame is allocated in a
// fresh *image.RGBA owned by opts.OnFrame. When opts.LendFrames is true,
// Client reuses one pixel buffer and image.RGBA header across frames, so
// Frame.Image and Frame.Image.Pix are valid only until opts.OnFrame returns.
func NewClientWithOptions(conn io.ReadWriteCloser, opts ClientOptions) *Client {
	c := &Client{
		conn:       conn,
		onStatus:   opts.OnStatus,
		onFrameGen: opts.OnFrame,
		onKill:     opts.OnKill,
		lendFrames: opts.LendFrames,
		dead:       make(chan struct{}),

		onAudioState: opts.OnAudioState,
		onAudio:      opts.OnAudio,
	}
	go c.read()
	return c
}

// Dead is closed when the connection ends for any reason.
func (c *Client) Dead() <-chan struct{} { return c.dead }

// Err returns the error that caused the client connection to terminate, or nil
// if the client is still open or was closed cleanly via Close.
func (c *Client) Err() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

// Gen returns the most recent command generation sent by this client.
func (c *Client) Gen() uint64 { return c.gen.Load() }

func (c *Client) die(err error) {
	c.once.Do(func() {
		c.errMu.Lock()
		c.err = err
		c.errMu.Unlock()
		if c.conn != nil {
			_ = c.conn.Close()
		}
		if c.onKill != nil {
			c.onKill()
		}
		close(c.dead)
	})
}

const defaultWriteTimeout = 5 * time.Second

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

func (c *Client) sendLocked(typ byte, payload ...[]byte) error {
	timeout := c.writeTimeout
	if timeout <= 0 {
		timeout = defaultWriteTimeout
	}
	if wd, ok := c.conn.(writeDeadliner); ok {
		_ = wd.SetWriteDeadline(time.Now().Add(timeout))
		defer func() { _ = wd.SetWriteDeadline(time.Time{}) }()
	}
	if err := c.mw.writeMsg(c.conn, typ, payload...); err != nil {
		c.die(err)
		return err
	}
	return nil
}

func (c *Client) send(typ byte, payload ...[]byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.dead:
		return io.ErrClosedPipe
	default:
	}
	return c.sendLocked(typ, payload...)
}

func (c *Client) sendGen(typ byte, build func(gen uint64) []byte) (uint64, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.dead:
		return 0, io.ErrClosedPipe
	default:
	}
	gen := c.gen.Add(1)
	if err := c.sendLocked(typ, build(gen)); err != nil {
		return 0, err
	}
	return gen, nil
}

// Handshake names the kind of media this connection is for: KindVideo, KindAV,
// or one that the worker defines.
func (c *Client) Handshake(kind string) error {
	if len(kind) == 0 || len(kind) > maxNameLen {
		return fmt.Errorf("ntmediabox: invalid kind %q", kind)
	}
	if kind == KindAV {
		c.hasAudio.Store(true) // before the worker can answer
	}
	return c.send(msgHello, []byte(kind))
}

// Open loads a file by its bare name inside the worker's media directory.
func (c *Client) Open(name string) error {
	return c.OpenMedia(OpenRequest{Name: name})
}

func isBareFilename(name string) bool {
	if name == "" || len(name) > maxNameLen || name == "." || name == ".." || strings.HasPrefix(name, "-") || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == '/' || r == '\\' || r == ':' {
			return false
		}
	}
	return true
}

// OpenMedia loads media with optional sidecar captions, limits, and playback flags.
func (c *Client) OpenMedia(req OpenRequest) error {
	if !isBareFilename(req.Name) {
		return fmt.Errorf("ntmediabox: invalid media name %q", req.Name)
	}
	if len(req.Captions) > maxCaptions {
		return fmt.Errorf("ntmediabox: too many captions (%d > %d)", len(req.Captions), maxCaptions)
	}
	for _, cap := range req.Captions {
		if !isBareFilename(cap.Name) {
			return fmt.Errorf("ntmediabox: invalid caption name %q", cap.Name)
		}
	}
	_, err := c.sendGen(msgOpen, func(gen uint64) []byte {
		c.replaceStream(nil)
		return encodeOpen(gen, req)
	})
	return err
}

func (c *Client) Play() error  { return c.send(msgPlay) }
func (c *Client) Pause() error { return c.send(msgPause) }

// Seek seeks to t and advances the client's command generation.
func (c *Client) Seek(t time.Duration) error {
	if t < 0 {
		t = 0
	}
	_, err := c.sendGen(msgSeek, func(gen uint64) []byte {
		buf := make([]byte, 16)
		binary.BigEndian.PutUint64(buf[:8], gen)
		binary.BigEndian.PutUint64(buf[8:16], uint64(t))
		return buf
	})
	return err
}

// SelectTrack selects a track by kind (e.g. "sub") and ID ("off" to disable)
// and advances the client's command generation.
func (c *Client) SelectTrack(kind, id string) error {
	if len(kind) > maxTrackFieldLen || len(id) > maxTrackFieldLen {
		return fmt.Errorf("ntmediabox: track field too long")
	}
	_, err := c.sendGen(msgSelectTrack, func(gen uint64) []byte {
		buf := u64(gen)
		buf = appendStr(buf, kind, maxTrackFieldLen)
		buf = appendStr(buf, id, maxTrackFieldLen)
		return buf
	})
	return err
}

// SetCaptionOverlay toggles whether captions are suppressed from burned-in video
// rendering (true) or rendered into the video frames by the worker (false).
func (c *Client) SetCaptionOverlay(enabled bool) error {
	_, err := c.sendGen(msgCaptionOverlay, func(gen uint64) []byte {
		var b byte
		if enabled {
			b = 1
		}
		return append(u64(gen), b)
	})
	return err
}

// Resize sets the bounding box (in pixels) that decoded frames should fit within.
func (c *Client) Resize(w, h int) error {
	if w < 1 || h < 1 || w > MaxFrameSide || h > MaxFrameSide {
		return fmt.Errorf("ntmediabox: bad size %dx%d", w, h)
	}
	c.smu.Lock()
	c.maxW, c.maxH = max(c.maxW, w), max(c.maxH, h)
	c.smu.Unlock()
	var buf [8]byte
	binary.BigEndian.PutUint32(buf[:4], uint32(w))
	binary.BigEndian.PutUint32(buf[4:8], uint32(h))
	return c.send(msgResize, buf[:])
}

// Stop releases the active media but keeps the worker alive for the next Open.
func (c *Client) Stop() error {
	_, err := c.sendGen(msgClose, func(gen uint64) []byte {
		c.replaceStream(nil)
		return u64(gen)
	})
	return err
}

// Close ends the connection, and with it the worker.
func (c *Client) Close() error {
	c.die(nil)
	return nil
}

func (c *Client) read() {
	var readErr error
	defer func() {
		c.frameBuf = nil
		c.frameImg = image.RGBA{}
		c.die(readErr)
	}()
	var head [5]byte
	var fh [frameHeader]byte
	for {
		if _, err := io.ReadFull(c.conn, head[:]); err != nil {
			readErr = err
			return
		}
		n := binary.BigEndian.Uint32(head[:4])
		switch typ := head[4]; {
		case n < 1:
			readErr = ErrProtocol
			return
		case typ == msgStatus:
			if n > maxControlLen {
				readErr = ErrProtocol
				return
			}
			body := make([]byte, n-1)
			if _, err := io.ReadFull(c.conn, body); err != nil {
				readErr = err
				return
			}
			s, ok := parseStatus(body)
			if !ok {
				readErr = ErrProtocol
				return
			}
			if c.onStatus != nil {
				c.onStatus(s)
			}
		case typ == msgFrame:
			if n < 1+frameHeader || n > 1+frameHeader+MaxFrameSide*MaxFrameSide*4 {
				readErr = ErrProtocol
				return
			}
			if _, err := io.ReadFull(c.conn, fh[:]); err != nil {
				readErr = err
				return
			}
			gen := binary.BigEndian.Uint64(fh[0:8])
			seq := binary.BigEndian.Uint64(fh[8:16])
			w := binary.BigEndian.Uint32(fh[16:20])
			h := binary.BigEndian.Uint32(fh[20:24])
			c.smu.Lock()
			maxW, maxH := c.maxW, c.maxH
			c.smu.Unlock()
			// Checked before pixel memory is allocated or grown.
			if w < 1 || h < 1 || w > uint32(maxW) || h > uint32(maxH) || uint64(n) != 1+frameHeader+uint64(w)*uint64(h)*4 {
				readErr = ErrProtocol
				return
			}
			var img *image.RGBA
			if c.lendFrames {
				need := int(w) * int(h) * 4
				if cap(c.frameBuf) < need {
					c.frameImg = image.RGBA{}
					c.frameBuf = nil
					c.frameBuf = make([]byte, need)
				}
				pix := c.frameBuf[:need:need]
				if _, err := io.ReadFull(c.conn, pix); err != nil {
					readErr = err
					return
				}
				c.frameImg = image.RGBA{
					Pix:    pix,
					Stride: int(w) * 4,
					Rect:   image.Rect(0, 0, int(w), int(h)),
				}
				img = &c.frameImg
			} else {
				img = image.NewRGBA(image.Rect(0, 0, int(w), int(h)))
				if _, err := io.ReadFull(c.conn, img.Pix); err != nil {
					readErr = err
					return
				}
			}
			if c.onFrame != nil {
				c.onFrame(img)
			}
			if c.onFrameGen != nil {
				c.onFrameGen(Frame{Gen: gen, Seq: seq, Image: img})
			}
		case typ == msgAudioState && c.hasAudio.Load():
			if readErr = c.readAudioState(n); readErr != nil {
				return
			}
		case typ == msgAudio && c.hasAudio.Load():
			if readErr = c.readAudio(n); readErr != nil {
				return
			}
		case typ == msgStreamAck:
			var body [16]byte
			if n != 1+uint32(len(body)) {
				readErr = ErrProtocol
				return
			}
			if _, err := io.ReadFull(c.conn, body[:]); err != nil {
				readErr = err
				return
			}
			if !c.ackStream(binary.BigEndian.Uint64(body[:8]), binary.BigEndian.Uint64(body[8:])) {
				readErr = ErrProtocol
				return
			}
		default:
			readErr = ErrProtocol
			return
		}
	}
}

func encodeOpen(gen uint64, req OpenRequest) []byte {
	var flags byte
	if req.Autoplay {
		flags |= openFlagAutoplay
	}
	if req.Loop {
		flags |= openFlagLoop
	}
	if req.CaptionOverlay {
		flags |= openFlagCaptionOverlay
	}
	maxW := max(req.Limits.MaxWidth, 0)
	maxH := max(req.Limits.MaxHeight, 0)
	buf := make([]byte, 0, 64)
	buf = binary.BigEndian.AppendUint64(buf, gen)
	buf = append(buf, flags)
	buf = binary.BigEndian.AppendUint64(buf, uint64(max(req.Limits.MaxFileBytes, 0)))
	buf = binary.BigEndian.AppendUint32(buf, uint32(maxW))
	buf = binary.BigEndian.AppendUint32(buf, uint32(maxH))
	buf = binary.BigEndian.AppendUint64(buf, uint64(max(req.Limits.MaxPixels, 0)))
	buf = appendStr(buf, req.Name, maxNameLen)
	caps := req.Captions
	if len(caps) > maxCaptions {
		caps = caps[:maxCaptions]
	}
	buf = append(buf, byte(len(caps)))
	for _, cap := range caps {
		buf = appendStr(buf, cap.Name, maxNameLen)
		buf = appendStr(buf, cap.Label, maxTrackFieldLen)
		buf = appendStr(buf, cap.Language, maxTrackFieldLen)
		var def byte
		if cap.Default {
			def = 1
		}
		buf = append(buf, def)
	}
	return buf
}

func parseOpen(b []byte) (uint64, OpenRequest, bool) {
	const fixedHeader = 8 + 1 + 8 + 4 + 4 + 8
	if len(b) < fixedHeader {
		return 0, OpenRequest{}, false
	}
	gen := binary.BigEndian.Uint64(b[0:8])
	flags := b[8]
	maxFileBytes := int64(binary.BigEndian.Uint64(b[9:17]))
	maxW := int(binary.BigEndian.Uint32(b[17:21]))
	maxH := int(binary.BigEndian.Uint32(b[21:25]))
	maxPixels := int64(binary.BigEndian.Uint64(b[25:33]))
	if maxFileBytes < 0 || maxPixels < 0 || maxW < 0 || maxH < 0 {
		return 0, OpenRequest{}, false
	}
	rest := b[fixedHeader:]
	name, rest, ok := readStr(rest, maxNameLen)
	if !ok || !isBareFilename(name) || len(rest) < 1 {
		return 0, OpenRequest{}, false
	}
	numCaps := int(rest[0])
	rest = rest[1:]
	if numCaps > maxCaptions {
		return 0, OpenRequest{}, false
	}
	var caps []Caption
	if numCaps > 0 {
		caps = make([]Caption, 0, numCaps)
		for range numCaps {
			var c Caption
			c.Name, rest, ok = readStr(rest, maxNameLen)
			if !ok || !isBareFilename(c.Name) {
				return 0, OpenRequest{}, false
			}
			c.Label, rest, ok = readStr(rest, maxTrackFieldLen)
			if !ok {
				return 0, OpenRequest{}, false
			}
			c.Language, rest, ok = readStr(rest, maxTrackFieldLen)
			if !ok || len(rest) < 1 {
				return 0, OpenRequest{}, false
			}
			c.Default = rest[0] != 0
			rest = rest[1:]
			caps = append(caps, c)
		}
	}
	if len(rest) != 0 {
		return 0, OpenRequest{}, false
	}
	return gen, OpenRequest{
		Name:     name,
		Captions: caps,
		Limits: Limits{
			MaxFileBytes: maxFileBytes,
			MaxWidth:     maxW,
			MaxHeight:    maxH,
			MaxPixels:    maxPixels,
		},
		Autoplay:       flags&openFlagAutoplay != 0,
		Loop:           flags&openFlagLoop != 0,
		CaptionOverlay: flags&openFlagCaptionOverlay != 0,
	}, true
}

func encodeStatus(s Status) []byte {
	return appendStatus(make([]byte, 0, 64), s)
}

func appendStatus(buf []byte, s Status) []byte {
	buf = binary.BigEndian.AppendUint64(buf, s.Gen)
	buf = append(buf, byte(s.State))
	buf = binary.BigEndian.AppendUint64(buf, uint64(max(s.Position, 0)))
	buf = binary.BigEndian.AppendUint64(buf, uint64(max(s.Duration, 0)))
	buf = appendStr(buf, s.Err, maxErrLen)
	buf = appendStr(buf, s.CaptionText, maxCaptionTextLen)
	tracks := s.CaptionTracks
	if len(tracks) > maxTracks {
		tracks = tracks[:maxTracks]
	}
	buf = append(buf, byte(len(tracks)))
	for _, tr := range tracks {
		buf = appendStr(buf, tr.ID, maxTrackFieldLen)
		buf = appendStr(buf, tr.Label, maxTrackFieldLen)
		buf = appendStr(buf, tr.Language, maxTrackFieldLen)
		buf = appendStr(buf, tr.Kind, maxTrackFieldLen)
		var sel byte
		if tr.Selected {
			sel = 1
		}
		buf = append(buf, sel)
	}
	return buf
}

func parseStatus(b []byte) (Status, bool) {
	const fixedHeader = 8 + 1 + 8 + 8
	if len(b) < fixedHeader {
		return Status{}, false
	}
	s := Status{
		Gen:      binary.BigEndian.Uint64(b[0:8]),
		State:    State(b[8]),
		Position: time.Duration(binary.BigEndian.Uint64(b[9:17])),
		Duration: time.Duration(binary.BigEndian.Uint64(b[17:25])),
	}
	if s.State < Idle || s.State > Failed || s.Position < 0 || s.Duration < 0 {
		return Status{}, false
	}
	rest := b[fixedHeader:]
	rawErrLen := len(rest)
	var ok bool
	s.Err, rest, ok = readCleanStr(rest, maxErrLen, false)
	if !ok {
		return Status{}, false
	}
	if s.Err == "" && rawErrLen-len(rest) > 2 {
		s.Err = unprintableWorkerErr
	}
	s.CaptionText, rest, ok = readCleanStr(rest, maxCaptionTextLen, true)
	if !ok || len(rest) < 1 {
		return Status{}, false
	}
	numTracks := int(rest[0])
	rest = rest[1:]
	if numTracks > maxTracks {
		return Status{}, false
	}
	if numTracks > 0 {
		s.CaptionTracks = make([]Track, 0, numTracks)
		for range numTracks {
			var tr Track
			tr.ID, rest, ok = readCleanStr(rest, maxTrackFieldLen, false)
			if !ok {
				return Status{}, false
			}
			tr.Label, rest, ok = readCleanStr(rest, maxTrackFieldLen, false)
			if !ok {
				return Status{}, false
			}
			tr.Language, rest, ok = readCleanStr(rest, maxTrackFieldLen, false)
			if !ok {
				return Status{}, false
			}
			tr.Kind, rest, ok = readCleanStr(rest, maxTrackFieldLen, false)
			if !ok || len(rest) < 1 {
				return Status{}, false
			}
			tr.Selected = rest[0] != 0
			rest = rest[1:]
			s.CaptionTracks = append(s.CaptionTracks, tr)
		}
	}
	if len(rest) != 0 {
		return Status{}, false
	}
	return s, true
}

func statusEqual(a, b Status) bool {
	return a.Gen == b.Gen &&
		a.State == b.State &&
		a.Position == b.Position &&
		a.Duration == b.Duration &&
		a.Err == b.Err &&
		a.CaptionText == b.CaptionText &&
		slices.Equal(a.CaptionTracks, b.CaptionTracks)
}

// Serve runs the worker's end of a connection until the connection closes or
// a protocol error occurs. open returns the Decoder for the kind named in the
// client's handshake. In a session of KindAV, a Decoder that is also an
// AudioDecoder has the sound of its streams sent too.
func Serve(conn io.ReadWriter, open func(kind string) (Decoder, error)) error {
	return serve(conn, open, nil)
}

func serve(conn io.ReadWriter, open func(kind string) (Decoder, error), ticks <-chan time.Time) error {
	var head [5]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(head[:4])
	if head[4] != msgHello || n < 2 || n > maxControlLen {
		return ErrProtocol
	}
	kind := make([]byte, n-1)
	if _, err := io.ReadFull(conn, kind); err != nil {
		return err
	}
	d, err := open(string(kind))
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	var audio workerAudio
	if string(kind) == KindAV {
		audio.d, _ = d.(AudioDecoder)
	}

	type command struct {
		typ    byte
		body   []byte
		stream *workerStream // msgOpenStream
		req    StreamRequest
	}
	commands := make(chan command, 16)
	readErr := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		var rhead [5]byte
		// Media goes straight to the stream, not through the command loop: a
		// decoder that is slow to load must not make the host's writes wait.
		var incoming *workerStream
		for {
			if _, err := io.ReadFull(conn, rhead[:]); err != nil {
				readErr <- err
				return
			}
			n := binary.BigEndian.Uint32(rhead[:4])
			if n < 1 || n > maxControlLen {
				readErr <- ErrProtocol
				return
			}
			body := make([]byte, n-1)
			if _, err := io.ReadFull(conn, body); err != nil {
				readErr <- err
				return
			}
			cmd := command{typ: rhead[4], body: body}
			switch cmd.typ {
			case msgStreamData, msgStreamEnd:
				if !incoming.receive(cmd.typ, body) {
					readErr <- ErrProtocol
					return
				}
				continue
			case msgOpenStream:
				g, req, ok := parseOpenStream(body)
				if !ok {
					readErr <- ErrProtocol
					return
				}
				incoming = newWorkerStream(g)
				cmd.stream, cmd.req = incoming, req
			case msgOpen, msgClose:
				incoming = nil
			}
			select {
			case <-done:
				return
			case commands <- cmd:
			}
		}
	}()

	w, h := 0, 0
	loaded := false
	var gen uint64
	var seq uint64
	var stream *workerStream
	defer func() { stream.close() }() // before d.Close, which may wait for its reader
	var last Status
	hasLast := false
	lastErr := ""
	fail := func(err error) {
		if err != nil {
			lastErr = err.Error()
		}
	}
	unload := func() {
		if u, ok := d.(Unloader); ok {
			fail(u.Unload())
		} else {
			fail(d.Pause())
		}
		loaded = false
	}
	var mw msgWriter
	var statusBuf []byte
	var fhead [frameHeader]byte
	if ticks == nil {
		tick := time.NewTicker(serveInterval)
		defer tick.Stop()
		ticks = tick.C
	}
	for {
		select {
		case err := <-readErr:
			return err
		case c := <-commands:
			switch c.typ {
			case msgOpen:
				g, req, ok := parseOpen(c.body)
				if !ok {
					return ErrProtocol
				}
				gen = g
				lastErr = ""
				hasLast = false
				stream.close()
				stream = nil
				audio.stop()
				fail(d.Load(req))
				loaded = true
			case msgPlay:
				if len(c.body) != 0 {
					return ErrProtocol
				}
				fail(d.Play())
			case msgPause:
				if len(c.body) != 0 {
					return ErrProtocol
				}
				fail(d.Pause())
			case msgSeek:
				if len(c.body) != 16 {
					return ErrProtocol
				}
				gen = binary.BigEndian.Uint64(c.body[:8])
				fail(d.Seek(time.Duration(binary.BigEndian.Uint64(c.body[8:16]))))
			case msgSelectTrack:
				if len(c.body) < 8 {
					return ErrProtocol
				}
				g := binary.BigEndian.Uint64(c.body[:8])
				tkind, rest, ok := readStr(c.body[8:], maxTrackFieldLen)
				if !ok {
					return ErrProtocol
				}
				tid, rest, ok := readStr(rest, maxTrackFieldLen)
				if !ok || len(rest) != 0 {
					return ErrProtocol
				}
				gen = g
				fail(d.SelectTrack(tkind, tid))
			case msgCaptionOverlay:
				if len(c.body) != 9 {
					return ErrProtocol
				}
				gen = binary.BigEndian.Uint64(c.body[:8])
				fail(d.SetCaptionOverlay(c.body[8] != 0))
			case msgResize:
				if len(c.body) != 8 {
					return ErrProtocol
				}
				rw := int(binary.BigEndian.Uint32(c.body[:4]))
				rh := int(binary.BigEndian.Uint32(c.body[4:8]))
				if rw < 1 || rh < 1 || rw > MaxFrameSide || rh > MaxFrameSide {
					return ErrProtocol
				}
				w, h = rw, rh
			case msgClose:
				if len(c.body) != 8 {
					return ErrProtocol
				}
				gen = binary.BigEndian.Uint64(c.body[:8])
				lastErr = ""
				hasLast = false
				stream.close()
				stream = nil
				audio.stop()
				unload()
			case msgOpenStream:
				gen = c.stream.gen
				lastErr = ""
				hasLast = false
				stream.close()
				stream = c.stream
				if sd, ok := d.(StreamDecoder); ok {
					fail(sd.LoadStream(c.req, stream))
					loaded = true
				} else {
					unload()
					fail(errNoStreams)
				}
				audio.open(gen)
				if lastErr != "" {
					stream.close() // what still arrives is dropped
					audio.stop()
				}
			default:
				return ErrProtocol
			}
		case <-ticks:
			if stream != nil {
				if n, news := stream.acknowledge(); news {
					var ack [16]byte
					binary.BigEndian.PutUint64(ack[:8], stream.gen)
					binary.BigEndian.PutUint64(ack[8:], n)
					if err := mw.writeMsg(conn, msgStreamAck, ack[:]); err != nil {
						return err
					}
				}
			}
			// Before the status, so that a stream's last sound comes before
			// the word that it has ended.
			if err := audio.round(conn, &mw); err != nil {
				return err
			}
			var s Status
			if loaded {
				var err error
				s, err = d.Status()
				fail(err)
			} else {
				s = Status{State: Idle}
			}
			s.Gen = gen
			if lastErr != "" {
				s.State = Failed
				s.Err = lastErr
			} else if s.Err != "" && s.State != Failed {
				s.State = Failed
			}
			if !hasLast || !statusEqual(s, last) {
				last = s
				hasLast = true
				statusBuf = appendStatus(statusBuf[:0], s)
				if err := mw.writeMsg(conn, msgStatus, statusBuf); err != nil {
					return err
				}
			}
			if !loaded || w == 0 {
				continue
			}
			rgba, fw, fh, err := d.Frame(w, h)
			if err != nil {
				fail(err)
				continue
			}
			if rgba == nil {
				continue
			}
			// Checked here so a decoder bug surfaces as a Failed status with a
			// reason, not as the host killing the worker for a protocol violation.
			if fw < 1 || fh < 1 || fw > w || fh > h || uint64(len(rgba)) != uint64(fw)*uint64(fh)*4 {
				fail(fmt.Errorf("decoder returned an invalid %dx%d frame (%d bytes) for a %dx%d box", fw, fh, len(rgba), w, h))
				continue
			}
			seq++
			binary.BigEndian.PutUint64(fhead[0:8], gen)
			binary.BigEndian.PutUint64(fhead[8:16], seq)
			binary.BigEndian.PutUint32(fhead[16:20], uint32(fw))
			binary.BigEndian.PutUint32(fhead[20:24], uint32(fh))
			if err := mw.writeMsg(conn, msgFrame, fhead[:], rgba); err != nil {
				return err
			}
		}
	}
}
