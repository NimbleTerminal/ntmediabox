// Copyright (c) 2026 Neomantra Corp. All rights reserved.
// SPDX-License-Identifier: AGPL-3.0-only WITH LicenseRef-NimbleTerminal-Linking-Exception OR LicenseRef-Neomantra-Commercial

// Package ntmediabox runs native media and document decoders in a separate
// OS-confined helper process and speaks a bounds-checked binary frame protocol
// over the helper's socket or pipe.
//
// The host process treats the worker as hostile: every control message length
// and frame dimension is validated before memory is allocated, and any protocol
// violation terminates the connection and kills the worker.
//
// The pure-Go wire protocol and client/server types are also available as a
// standalone MIT-licensed subpackage at nimbleterminal.dev/ntmediabox/pkg/mediabox.
package ntmediabox

import (
	"image"
	"io"

	"nimbleterminal.dev/ntmediabox/pkg/mediabox"
)

// MaxFrameSide bounds a video frame's width and height in pixels.
const MaxFrameSide = mediabox.MaxFrameSide

// Wire bounds of the streaming media protocol.
const (
	MaxControlBytes     = mediabox.MaxControlBytes
	FrameHeaderBytes    = mediabox.FrameHeaderBytes
	MaxCaptions         = mediabox.MaxCaptions
	MaxTracks           = mediabox.MaxTracks
	MaxErrBytes         = mediabox.MaxErrBytes
	MaxCaptionTextBytes = mediabox.MaxCaptionTextBytes
	MaxTrackFieldBytes  = mediabox.MaxTrackFieldBytes
	MaxNameBytes        = mediabox.MaxNameBytes
	MaxStreamChunkBytes = mediabox.MaxStreamChunkBytes
	StreamWindowBytes   = mediabox.StreamWindowBytes
	AudioSampleRate     = mediabox.AudioSampleRate
	MaxAudioChannels    = mediabox.MaxAudioChannels
	MaxAudioChunkFrames = mediabox.MaxAudioChunkFrames
	AudioHeaderBytes    = mediabox.AudioHeaderBytes
)

// Kinds of media a session can carry (Client.Handshake). KindAV is KindVideo
// with the timed sound of streams.
const (
	KindVideo = mediabox.KindVideo
	KindAV    = mediabox.KindAV
)

// State is what a media decoder is doing.
type State = mediabox.State

const (
	Idle      = mediabox.Idle
	Loading   = mediabox.Loading
	Buffering = mediabox.Buffering
	Playing   = mediabox.Playing
	Paused    = mediabox.Paused
	Ended     = mediabox.Ended
	Failed    = mediabox.Failed
)

// Caption describes a sidecar subtitle file inside the worker's media directory.
type Caption = mediabox.Caption

// Limits bounds media container metadata and file size inside the worker.
type Limits = mediabox.Limits

// OpenRequest configures a media load inside the worker.
type OpenRequest = mediabox.OpenRequest

// Track describes an embedded or external subtitle/caption track.
type Track = mediabox.Track

// Status is a worker's playback report.
type Status = mediabox.Status

// Frame is a decoded RGBA video frame tagged with the worker's active command generation.
type Frame = mediabox.Frame

// Decoder is one kind of media decoder running inside the confined worker process.
// Serve has finished reading the rgba slice returned by Frame before calling
// the Decoder again, so a Decoder may reuse its frame buffer across calls.
type Decoder = mediabox.Decoder

// Unloader is an optional interface a Decoder may implement to release media on Stop.
type Unloader = mediabox.Unloader

// StreamRequest configures a byte stream (Client.OpenStream): its picture
// limits, and whether it is a live feed (Live).
type StreamRequest = mediabox.StreamRequest

// Stream is the host's end of a byte stream.
type Stream = mediabox.Stream

// StreamDecoder is an optional interface for a Decoder that can play bytes as
// they arrive instead of a file.
type StreamDecoder = mediabox.StreamDecoder

// AudioDecoder is an optional interface for a StreamDecoder that also has a
// stream's sound. Serve asks it in KindAV sessions only.
type AudioDecoder = mediabox.AudioDecoder

// AudioState says what sound a stream has.
type AudioState = mediabox.AudioState

// AudioChunk is a piece of a stream's sound.
type AudioChunk = mediabox.AudioChunk

// Client is the host process's end of a media worker connection.
type Client = mediabox.Client

// ClientOptions configures a host-side streaming media Client.
type ClientOptions = mediabox.ClientOptions

// ErrProtocol indicates a wire protocol violation.
var ErrProtocol = mediabox.ErrProtocol

// ErrStreamClosed reports a stream that has ended or been replaced.
var ErrStreamClosed = mediabox.ErrStreamClosed

// NewClient starts reading from conn. The callbacks run on the reader goroutine
// and must not block. Each frame is delivered in a fresh *image.RGBA owned by
// the onFrame callback, which may retain it after returning.
func NewClient(conn io.ReadWriteCloser, onStatus func(Status), onFrame func(*image.RGBA)) *Client {
	return mediabox.NewClient(conn, onStatus, onFrame)
}

// NewClientWithGen starts reading from conn and delivers each decoded frame
// together with the worker's active command generation. The callbacks run on
// the reader goroutine and must not block. Each frame is delivered in a fresh
// *image.RGBA owned by the onFrame callback, which may retain Frame.Image after
// returning.
func NewClientWithGen(conn io.ReadWriteCloser, onStatus func(Status), onFrame func(Frame)) *Client {
	return mediabox.NewClientWithGen(conn, onStatus, onFrame)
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
	return mediabox.NewClientWithKill(conn, onStatus, onFrame, onKill)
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
	return mediabox.NewClientWithOptions(conn, opts)
}

// StartMediaHelper starts a confined worker process via StartHelper and returns
// a Client wired to kill and reap the worker when closed, when an outbound
// command write fails, or when a protocol violation or EOF occurs. onStatus and
// onFrame are serialized on the reader goroutine and must not block. Each frame
// is delivered in a fresh *image.RGBA owned by the onFrame callback, which may
// retain Frame.Image after returning.
func StartMediaHelper(cfg HelperConfig, onStatus func(Status), onFrame func(Frame)) (*Client, *Helper, error) {
	return StartMediaHelperWithOptions(cfg, ClientOptions{
		OnStatus: onStatus,
		OnFrame:  onFrame,
	})
}

// StartMediaHelperWithOptions starts a confined worker process via StartHelper
// and returns a Client configured by opts and wired to kill and reap the
// worker (before invoking opts.OnKill, if non-nil) when closed, when an
// outbound command write fails, or when a protocol violation, I/O error, or EOF
// occurs.
//
// opts.OnStatus and opts.OnFrame are serialized on the reader goroutine and
// must not block. opts.OnKill runs on whichever goroutine first terminates the
// client (potentially concurrently with OnStatus or OnFrame) and must not wait
// on Dead() or call Close or command methods on the Client (see
// ClientOptions.OnKill).
//
// When opts.LendFrames is false (the default), opts.OnFrame owns Frame.Image.
// When opts.LendFrames is true, Frame.Image and Frame.Image.Pix are valid only
// until opts.OnFrame returns.
func StartMediaHelperWithOptions(cfg HelperConfig, opts ClientOptions) (*Client, *Helper, error) {
	h, err := StartHelper(cfg)
	if err != nil {
		return nil, nil, err
	}
	userKill := opts.OnKill
	opts.OnKill = func() {
		_ = h.Close()
		if userKill != nil {
			userKill()
		}
	}
	c := NewClientWithOptions(h.Conn, opts)
	return c, h, nil
}

// Serve runs the worker's end of a connection until the connection closes or
// a protocol error occurs. open returns the Decoder for the kind named in the
// client's handshake.
func Serve(conn io.ReadWriter, open func(kind string) (Decoder, error)) error {
	return mediabox.Serve(conn, open)
}
