// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

package ntmediabox

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"net"
	"testing"
	"time"
)

type stubRootDecoder struct{}

func (stubRootDecoder) Load(OpenRequest) error           { return nil }
func (stubRootDecoder) Play() error                      { return nil }
func (stubRootDecoder) Pause() error                     { return nil }
func (stubRootDecoder) Seek(time.Duration) error         { return nil }
func (stubRootDecoder) SelectTrack(string, string) error { return nil }
func (stubRootDecoder) SetCaptionOverlay(bool) error     { return nil }
func (stubRootDecoder) Status() (Status, error)          { return Status{State: Paused}, nil }
func (stubRootDecoder) Frame(int, int) ([]byte, int, int, error) {
	return bytes.Repeat([]byte{1, 2, 3, 255}, 4), 2, 2, nil
}
func (stubRootDecoder) Close() error { return nil }

func TestRootReexportsPlaybackAndRender(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	go func() {
		_ = Serve(b, func(string) (Decoder, error) { return stubRootDecoder{}, nil })
	}()

	frames := make(chan Frame, 4)
	c := NewClientWithGen(a, nil, func(f Frame) {
		select {
		case frames <- f:
		default:
		}
	})
	defer func() { _ = c.Close() }()
	if err := c.Handshake("video"); err != nil {
		t.Fatal(err)
	}
	if err := c.Resize(4, 4); err != nil {
		t.Fatal(err)
	}
	if err := c.Open("clip.mp4"); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-frames:
		if f.Image.Bounds() != image.Rect(0, 0, 2, 2) {
			t.Fatalf("unexpected frame bounds: %v", f.Image.Bounds())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame")
	}

	ra, rb := net.Pipe()
	defer func() { _ = ra.Close() }()
	defer func() { _ = rb.Close() }()
	go func() {
		_ = ServeRender(rb, RenderFunc(func(req RenderRequest) (RenderResponse, error) {
			img := image.NewRGBA(image.Rect(0, 0, 2, 2))
			img.SetRGBA(0, 0, color.RGBA{R: 7, G: 8, B: 9, A: 255})
			return RenderResponse{Pages: 1, Page: 1, Image: img, Ended: true}, nil
		}))
	}()
	rc := NewRenderClient(ra)
	defer func() { _ = rc.Close() }()
	resp, err := rc.Do(context.Background(), RenderRequest{Kind: "svg", Width: 4, Height: 4})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Image == nil || resp.Image.RGBAAt(0, 0) != (color.RGBA{R: 7, G: 8, B: 9, A: 255}) {
		t.Fatalf("unexpected render response: %+v", resp)
	}
}

func TestRootNewClientWithOptionsLendFrames(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	go func() {
		_ = Serve(b, func(string) (Decoder, error) { return stubRootDecoder{}, nil })
	}()

	ptrs := make(chan *byte, 4)
	c := NewClientWithOptions(a, ClientOptions{
		LendFrames: true,
		OnFrame: func(f Frame) {
			if f.Image.Bounds() != image.Rect(0, 0, 2, 2) {
				panic("unexpected bounds")
			}
			select {
			case ptrs <- &f.Image.Pix[0]:
			default:
			}
		},
	})
	defer func() { _ = c.Close() }()
	if err := c.Handshake("video"); err != nil {
		t.Fatal(err)
	}
	if err := c.Resize(4, 4); err != nil {
		t.Fatal(err)
	}
	if err := c.Open("clip.mp4"); err != nil {
		t.Fatal(err)
	}
	var p1, p2 *byte
	select {
	case p1 = <-ptrs:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first lent frame")
	}
	select {
	case p2 = <-ptrs:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second lent frame")
	}
	if p1 != p2 {
		t.Fatalf("lent frames did not reuse backing buffer: %p vs %p", p1, p2)
	}
}

type stubStreamDecoder struct {
	stubRootDecoder
	got chan []byte
}

func (d stubStreamDecoder) LoadStream(req StreamRequest, r io.Reader) error {
	go func() { b, _ := io.ReadAll(r); d.got <- b }()
	return nil
}

func TestRootReexportsStreams(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	d := stubStreamDecoder{got: make(chan []byte, 1)}
	var _ StreamDecoder = d
	go func() {
		_ = Serve(b, func(string) (Decoder, error) { return d, nil })
	}()
	c := NewClientWithGen(a, nil, nil)
	if err := c.Handshake("video"); err != nil {
		t.Fatal(err)
	}
	var s *Stream
	s, err := c.OpenStream(StreamRequest{Limits: Limits{MaxWidth: 640}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if n, err := s.Write(ctx, []byte("media")); n != 5 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if err := s.End(); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-d.got:
		if string(b) != "media" {
			t.Fatalf("read %q", b)
		}
	case <-ctx.Done():
		t.Fatal("the stream did not arrive")
	}
	if _, err := s.Write(ctx, []byte("x")); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Write after End = %v", err)
	}
	if MaxStreamChunkBytes > MaxControlBytes || StreamWindowBytes < MaxStreamChunkBytes {
		t.Fatal("stream bounds")
	}
}
