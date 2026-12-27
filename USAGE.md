# Usage & Multi-Language Worker Guide (`ntmediabox`)

Most Bubble Tea applications use the higher-level Nimble Terminal widgets
([`ntvideo`](https://github.com/NimbleTerminal/ntvideo),
[`ntpdf`](https://github.com/NimbleTerminal/ntpdf),
[`ntsvg`](https://github.com/NimbleTerminal/ntsvg),
[`ntpicture`](https://github.com/NimbleTerminal/ntpicture),
[`nttypeset`](https://github.com/NimbleTerminal/nttypeset),
[`ntbrowser`](https://github.com/NimbleTerminal/ntbrowser), and
[`gloss`](https://github.com/NimbleMarkets/gloss)).

Reach for `ntmediabox` directly when you are wiring a **host process to a
sandboxed media or document worker** — whether that worker is written in **Go**,
**C++**, **Rust**, or **Python**.

---

## 1. Go Host & Worker (`StartRenderHelper` & `ServeRender`)

Use `StartRenderHelper` and `ServeRender` for request/response document, vector,
diagram, font, or still-image rendering.

### Worker side (Go)

```go
package main

import (
	"fmt"
	"os"

	"nimbleterminal.dev/ntmediabox"
)

func runRenderWorker() {
	err := ntmediabox.ServeRender(ntmediabox.WorkerConn(), ntmediabox.RenderFunc(
		func(req ntmediabox.RenderRequest) (ntmediabox.RenderResponse, error) {
			switch req.Kind {
			case "pdf-render":
				img, totalPages, ptW, ptH, err := rasterizePDFPage(req.Data, req.Page, req.DPI)
				if err != nil {
					// Application-level errors are returned in RenderResponse.Err
					// so the worker session stays alive for subsequent requests.
					return ntmediabox.RenderResponse{Err: err.Error()}, nil
				}
				return ntmediabox.RenderResponse{
					Pages:  totalPages,
					Page:   req.Page,
					Width:  ptW,
					Height: ptH,
					Image:  ntmediabox.ToRGBA(img),
				}, nil
			default:
				return ntmediabox.RenderResponse{
					Err: fmt.Sprintf("unsupported kind %q", req.Kind),
				}, nil
			}
		},
	))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
```

### Host side (Go)

```go
rc, helper, err := ntmediabox.StartRenderHelper(ntmediabox.HelperConfig{
	Policy:     ntmediabox.DefaultPolicy(workerBin),
	WorkerPath: workerBin,
	WorkerArgs: []string{"--render-worker"},
})
if err != nil {
	return err
}
defer helper.Close()
defer rc.Close()

ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()

resp, err := rc.Do(ctx, ntmediabox.RenderRequest{
	Kind:      "pdf-render",
	Name:      "manual.pdf",
	Page:      1,
	Width:     1600,
	Height:    1200,
	DPI:       150,
	MaxPixels: 1600 * 1200,
	Data:      pdfBytes,
})
if err != nil {
	var appErr *ntmediabox.RenderError
	if errors.As(err, &appErr) && !appErr.Ended {
		// The worker rejected this request (for example, a corrupt file) and
		// is still serving; rc can be used for the next request.
		return fmt.Errorf("render failed: %w", err)
	}
	// Anything else means the connection or the worker process is gone.
	return fmt.Errorf("render worker died (%w): %s", err, helper.Stderr())
}
// resp.Image is a bounds-checked *image.RGBA ready for ntpicture.
```

`Do` never times out on its own, so always pass a context with a deadline.
Requests are served one at a time: a `Do` whose context ends while it is still
waiting behind another request returns the context error and leaves the worker
running, while one whose context ends after the request was sent closes the
connection and kills the worker.

`ServeRender` checks every handler result against the request before sending
it. An image larger than the request's `Width`, `Height`, or `MaxPixels`, or a
non-finite or negative intrinsic size, is returned to the host as a
`*RenderError` describing the problem instead of being sent. A worker written
in another language must apply the same limits itself: the host treats any
out-of-bounds reply as a protocol violation and kills the worker.

---

## 2. Go Streaming Media (`StartMediaHelper` & `Serve`)

Use `StartMediaHelper` and `Serve` for continuous video or animation playback
where the worker pushes decoded RGBA frames and status updates at its own cadence.

### Worker side (Go)

Implement `ntmediabox.Decoder` (`Load`, `Play`, `Pause`, `Seek`, `SelectTrack`,
`SetCaptionOverlay`, `Status`, `Frame`, `Close`) and optionally
`ntmediabox.Unloader` (`Unload`), then call `Serve`:

```go
err := ntmediabox.Serve(ntmediabox.WorkerConn(), func(kind string) (ntmediabox.Decoder, error) {
	if kind != "video" {
		return nil, fmt.Errorf("unsupported kind %q", kind)
	}
	return newMPVDecoder(), nil
})
```

`Serve` writes directly from the `rgba` slice returned by `Decoder.Frame` and
finishes reading it before calling the `Decoder` again, so a decoder may reuse
one backing pixel buffer across frames.

### Host side (Go)

```go
client, helper, err := ntmediabox.StartMediaHelper(
	ntmediabox.HelperConfig{
		Policy:     ntmediabox.DefaultPolicy(workerBin, stagedMediaDir),
		WorkerPath: workerBin,
	},
	func(st ntmediabox.Status) {
		// Called on the reader goroutine; do not block.
		// Compare st.Gen against client.Gen() to ignore stale statuses.
	},
	func(fr ntmediabox.Frame) {
		// fr.Image is a fresh, bounds-checked *image.RGBA owned by this callback;
		// fr.Gen is the active generation.
	},
)
if err != nil {
	return err
}
defer helper.Close()
defer client.Close()

// Handshake must be the first message, and no frames are produced until the
// first Resize: the worker fits every frame inside the most recent size.
if err := client.Handshake("video"); err != nil {
	return err
}
if err := client.Resize(640, 360); err != nil {
	return err
}
if err := client.OpenMedia(ntmediabox.OpenRequest{
	Name: "clip.mp4", // bare filename inside stagedMediaDir
	Captions: []ntmediabox.Caption{
		{Name: "sub-0.srt", Label: "English", Language: "en", Default: true},
	},
	Limits: ntmediabox.Limits{
		MaxFileBytes: 100 << 20,
		MaxWidth:     1920,
		MaxHeight:    1080,
		MaxPixels:    1920 * 1080,
	},
	Autoplay:       false,
	Loop:           true,
	CaptionOverlay: true,
}); err != nil {
	return err
}
```

#### Reusing one frame buffer on the host (`LendFrames`)

`StartMediaHelper`, `NewClient`, `NewClientWithGen`, and `NewClientWithKill`
allocate a fresh `*image.RGBA` for every frame so the `onFrame` callback owns
the image and may keep it after returning. Callers that consume or copy pixels
synchronously inside `OnFrame` can eliminate per-frame allocations on the host
by passing `LendFrames: true` to `StartMediaHelperWithOptions` (or
`NewClientWithOptions`):

```go
client, helper, err := ntmediabox.StartMediaHelperWithOptions(
	ntmediabox.HelperConfig{
		Policy:     ntmediabox.DefaultPolicy(workerBin, stagedMediaDir),
		WorkerPath: workerBin,
	},
	ntmediabox.ClientOptions{
		LendFrames: true,
		OnStatus:   onStatus,
		OnFrame: func(fr ntmediabox.Frame) {
			// fr.Image and fr.Image.Pix are borrowed and valid only until
			// OnFrame returns; copy fr.Image.Pix into caller-owned memory if
			// the pixels are needed later.
			copyIntoSlot(fr.Image.Bounds(), fr.Image.Pix)
		},
	},
)
```

#### Playing bytes as they arrive (`OpenStream`)

A host that receives media over time, such as a live stream, can send the bytes
over the same connection instead of staging a file. The worker's decoder must
implement `ntmediabox.StreamDecoder`:

```go
func (d *decoder) LoadStream(req ntmediabox.StreamRequest, r io.Reader) error {
	// Start reading r on another goroutine, and return without waiting for it.
	// r returns io.EOF after End, and an error once the stream is replaced.
	return d.start(r)
}
```

```go
stream, err := client.OpenStream(ntmediabox.StreamRequest{
	Limits: ntmediabox.Limits{MaxWidth: 1920, MaxHeight: 1080, MaxPixels: 1920 * 1080},
})
if err != nil {
	return err
}
if err := client.Play(); err != nil { // a stream starts paused, like a file
	return err
}
go func() {
	for chunk := range chunks {
		if _, err := stream.Write(ctx, chunk); err != nil {
			return // ErrStreamClosed, ctx's error, or a dead worker
		}
	}
	_ = stream.End() // what was sent still plays; then Status reports Ended
}()
```

`Write` waits while the worker holds more than it has read, so call it from a
goroutine that may block, and never from a UI loop. `Play`, `Pause`, and
`Resize` do not wait behind it. The next `Open`, `OpenStream`, or `Stop`
replaces the stream; its `Write` and `End` then return `ErrStreamClosed`.
Statuses and frames carry the stream's generation, `stream.Gen()`, until a
later command raises it.

`StreamRequest.Live` marks a live feed. What a decoder does with it is the
decoder's affair: it may keep to the newest picture instead of playing every
one, or ignore the flag.

A decoder without `StreamDecoder` reports `Failed`. A worker built before
streams existed ends the connection at `OpenStream`, and one built before
v0.7.0 ends it when asked for a live stream, so ship the worker with its host.

| Message | Type | Direction | Payload |
| --- | --- | --- | --- |
| `msgOpenStream` | `15` | Host $\to$ Worker | `gen u64`, `maxWidth u32`, `maxHeight u32`, `maxPixels u64` (`0` is no limit), then optionally `flags u8` (bit 0: live; the other bits `0`), which the host sends only when a bit is set; a worker ends the connection on any other length or on any other bit |
| `msgStreamData` | `16` | Host $\to$ Worker | `stream u64`, then at least 1 and at most `16384` bytes of media |
| `msgStreamEnd` | `17` | Host $\to$ Worker | `stream u64` |
| `msgStreamAck` | `18` | Worker $\to$ Host | `stream u64`, `consumed u64`: the total read by the decoder so far |

`stream` is the `gen` of the `msgOpenStream` that began it. The host never has
more than `4 MiB` sent and unacknowledged.

#### The sound of a stream (`KindAV`)

A session begun with `client.Handshake(ntmediabox.KindAV)` carries what a
`KindVideo` session does and the sound of its streams besides. The worker's
decoder implements `ntmediabox.AudioDecoder` next to `StreamDecoder`:

```go
func (d *decoder) AudioState() (st ntmediabox.AudioState, known bool) {
	// known is false until the stream's sound has been looked at. Channels 0
	// with a Reason means that there is none, or none any more.
	return ntmediabox.AudioState{Rate: ntmediabox.AudioSampleRate, Channels: 2, MaxFrames: 1024}, true
}

func (d *decoder) AudioChunk() (c ntmediabox.AudioChunk, due bool) {
	// The decoder decides how early sound is sent. PTS is on the clock of
	// Status.Position.
	return d.nextDue()
}
```

The host is given both through `ClientOptions`. The callbacks run on the reader
goroutine, like `OnStatus`, and must not block:

```go
ntmediabox.ClientOptions{
	OnAudioState: func(st ntmediabox.AudioState) { player.Announce(st) },
	OnAudio:      func(c ntmediabox.AudioChunk) { player.Queue(c.PTS, slices.Clone(c.Samples)) },
}
```

A stream's sound that cannot be decoded is not an error of the stream: the
pictures go on, and `AudioState.Reason` says why it is silent. A decoder that
returns impossible sound ends the sound of that stream, not the connection.
Media opened by name has no sound.

| Message | Type | Direction | Payload |
| --- | --- | --- | --- |
| `msgAudioState` | `12` | Worker $\to$ Host | `stream u64`, `rate u32` (always `48000`), `channels u8` (`1` or `2`), `maxFrames u32` (at most `4096`), `reasonLen u16` (`0`); for no sound, `rate`, `channels` and `maxFrames` are `0` and the UTF-8 reason of at most `1024` bytes follows, empty when the stream simply has none |
| `msgAudio` | `13` | Worker $\to$ Host | `stream u64`, `seq u64` (rises from `1`), `time i64` in nanoseconds, `frames u32` (at most `maxFrames`), `flags u8` (bit 0: does not follow on from the chunk before), then `frames * channels` samples as `i16` |

The state comes before a stream's first sound and once more if the sound ends
early. A worker built before sound existed does not know the kind and ends the
connection, so ship the worker with its host. Type `14` is reserved.

---

## 3. Render Wire Protocol Specification (`0x20` / `0x21`)

Because `StartRenderHelper` speaks a simple big-endian binary protocol over
`fd 3`, you can write your render worker in **C++**, **Python**, or **Rust**
(for example, to call native MuPDF, Poppler, Skia, libvips, Pillow, or
Matplotlib) while keeping `StartRenderHelper` in your Go host.

Every message starts with a 5-byte frame header:

```
[u32 payload_len_plus_1 (big-endian)][u8 msg_type][payload (payload_len_plus_1 - 1 bytes)]
```

### `msgRenderReq` (`0x20`, Host $\to$ Worker)

| Field | Type | Description |
| --- | --- | --- |
| `kindLen` | `u16` | Byte length of `Kind` (`1..255`) |
| `kind` | `[kindLen]byte` | Operation kind (e.g. `"pdf-render"`, `"svg"`, `"image"`) |
| `nameLen` | `u16` | Byte length of `Name` (`0..255`) |
| `name` | `[nameLen]byte` | Diagnostic filename/label |
| `page` | `u32` | 1-indexed page or frame number |
| `width` | `u32` | Target/max width in pixels (`0` = `MaxRenderSide`) |
| `height` | `u32` | Target/max height in pixels (`0` = `MaxRenderSide`) |
| `dpi` | `u32` | Target DPI |
| `maxPixels` | `u64` | Maximum allowed `imgW * imgH` (`0` = `MaxRenderPixels`) |
| `region[0..3]` | `4 x f64` (IEEE-754 bits as `u64`) | Normalized `[nx, ny, nw, nh]` sub-rectangle (`32` bytes) |
| `flags` | `u32` | Bitflags (`1<<0` text, `1<<1` dark, `1<<2` animate) |
| `metaLen` | `u32` | Byte length of `Meta` (`<= 16 MiB`) |
| `dataLen` | `u32` | Byte length of `Data` (`<= 128 MiB`) |
| `meta` | `[metaLen]byte` | Optional structured parameters |
| `data` | `[dataLen]byte` | Optional raw document/image bytes |

*(The fixed block from `page` through `dataLen` is exactly `68` bytes.)*

### `msgRenderResp` (`0x21`, Worker $\to$ Host)

| Offset | Field | Type | Description |
| --- | --- | --- | --- |
| `0` | `flags` | `u8` | `1 << 0` (`respFlagEnded`) if the worker is closing the session |
| `1..5` | `pages` | `u32` | Total page/frame count |
| `5..9` | `page` | `u32` | 1-indexed resolved page number |
| `9..17` | `width` | `f64` (IEEE-754 `u64`) | Intrinsic width (points, pixels, or viewBox units) |
| `17..25` | `height` | `f64` (IEEE-754 `u64`) | Intrinsic height |
| `25..29` | `imgW` | `u32` | Raster width in pixels (`0` if no image) |
| `29..33` | `imgH` | `u32` | Raster height in pixels (`0` if no image) |
| `33..35` | `errLen` | `u16` | Byte length of UTF-8 error string (`<= 1024`); longer or invalid UTF-8 is a protocol violation |
| `35..39` | `metaLen` | `u32` | Byte length of `Meta` payload (`<= 16 MiB`) |
| `39..` | `err` | `[errLen]byte` | UTF-8 application error string |
| `...` | `meta` | `[metaLen]byte` | Optional metadata/text/JSON bytes |
| `...` | `pix` | `[imgW * imgH * 4]byte` | Tightly packed non-premultiplied/RGBA pixels (`Stride == imgW * 4`) |

*(The fixed response header is `39` bytes.)*

`width` and `height` must be finite and `>= 0`. `imgW`/`imgH` must not exceed
the request's `width`/`height` (or `8192` when the request passes `0`), and
`imgW * imgH` must not exceed the request's `maxPixels` (or `33554432` when it
passes `0`). The host kills a worker that breaks any of these rules.

---

## 4. C++ Render Worker Example (`fd 3`)

This self-contained C++20 worker loops over `msgRenderReq` messages on `fd 3`
and replies with `msgRenderResp` frames (ideal for wrapping C/C++ libraries like
MuPDF, Poppler, Skia, or libvips under `ntmediabox.StartRenderHelper`):

```cpp
// render_worker.cpp — compile with: c++ -O2 -std=c++20 render_worker.cpp -o render-worker
#include <cstdint>
#include <cstring>
#include <string>
#include <vector>
#include <unistd.h>

static constexpr int kWorkerFD = 3;
static constexpr uint8_t kMsgRenderReq  = 0x20;
static constexpr uint8_t kMsgRenderResp = 0x21;

static bool read_full(int fd, void* buf, size_t n) {
    uint8_t* p = static_cast<uint8_t*>(buf);
    while (n > 0) {
        ssize_t r = ::read(fd, p, n);
        if (r <= 0) return false;
        p += r;
        n -= static_cast<size_t>(r);
    }
    return true;
}

static bool write_full(int fd, const void* buf, size_t n) {
    const uint8_t* p = static_cast<const uint8_t*>(buf);
    while (n > 0) {
        ssize_t w = ::write(fd, p, n);
        if (w <= 0) return false;
        p += w;
        n -= static_cast<size_t>(w);
    }
    return true;
}

static uint16_t be16(const uint8_t* p) {
    return (uint16_t(p[0]) << 8) | uint16_t(p[1]);
}
static uint32_t be32(const uint8_t* p) {
    return (uint32_t(p[0]) << 24) | (uint32_t(p[1]) << 16) |
           (uint32_t(p[2]) << 8)  | uint32_t(p[3]);
}
static void put_be16(uint8_t* p, uint16_t v) {
    p[0] = uint8_t(v >> 8); p[1] = uint8_t(v);
}
static void put_be32(uint8_t* p, uint32_t v) {
    p[0] = uint8_t(v >> 24); p[1] = uint8_t(v >> 16);
    p[2] = uint8_t(v >> 8);  p[3] = uint8_t(v);
}
static void put_be64(uint8_t* p, uint64_t v) {
    put_be32(p, uint32_t(v >> 32));
    put_be32(p + 4, uint32_t(v));
}
static void put_f64(uint8_t* p, double d) {
    uint64_t bits = 0;
    std::memcpy(&bits, &d, sizeof(bits));
    put_be64(p, bits);
}

int main() {
    uint8_t fhead[5];
    while (read_full(kWorkerFD, fhead, sizeof(fhead))) {
        uint32_t frame_len = be32(fhead);
        if (fhead[4] != kMsgRenderReq || frame_len < 1 + 2 + 1 + 2 + 68) return 1;

        uint8_t len_buf[2];
        if (!read_full(kWorkerFD, len_buf, 2)) return 1;
        uint16_t kind_len = be16(len_buf);
        std::string kind(kind_len, '\0');
        if (!read_full(kWorkerFD, kind.data(), kind_len)) return 1;

        if (!read_full(kWorkerFD, len_buf, 2)) return 1;
        uint16_t name_len = be16(len_buf);
        std::string name(name_len, '\0');
        if (name_len > 0 && !read_full(kWorkerFD, name.data(), name_len)) return 1;

        uint8_t fixed[68];
        if (!read_full(kWorkerFD, fixed, sizeof(fixed))) return 1;
        uint32_t page     = be32(fixed + 0);
        uint32_t width    = be32(fixed + 4);
        uint32_t height   = be32(fixed + 8);
        uint64_t max_pixels = (uint64_t(be32(fixed + 16)) << 32) | be32(fixed + 20);
        uint32_t meta_len = be32(fixed + 60);
        uint32_t data_len = be32(fixed + 64);
        if (meta_len > (16u << 20) || data_len > (128u << 20)) return 1;

        std::vector<uint8_t> meta(meta_len), data(data_len);
        if (meta_len > 0 && !read_full(kWorkerFD, meta.data(), meta_len)) return 1;
        if (data_len > 0 && !read_full(kWorkerFD, data.data(), data_len)) return 1;

        // Example: synthesize a 2x2 RGBA image (replace with MuPDF/Skia/etc.).
        // The reply must fit the request: the host kills a worker whose image
        // exceeds width, height, or maxPixels (0 means 8192 / 8192 / 32 Mpx).
        if (max_pixels == 0 || max_pixels > (32ull << 20)) max_pixels = 32ull << 20;
        uint32_t img_w = width > 0 && width < 2 ? width : 2;
        uint32_t img_h = height > 0 && height < 2 ? height : 2;
        if (uint64_t(img_w) * img_h > max_pixels) img_w = img_h = 1;
        std::vector<uint8_t> rgba(size_t(img_w) * size_t(img_h) * 4, 0xff);

        uint8_t resp_hdr[5 + 39]{};
        uint32_t total_payload = 1 + 39 + uint32_t(rgba.size());
        put_be32(resp_hdr, total_payload);
        resp_hdr[4] = kMsgRenderResp;

        uint8_t* h = resp_hdr + 5;
        h[0] = 0; // flags
        put_be32(h + 1, 1);                  // pages
        put_be32(h + 5, page > 0 ? page : 1);// page
        put_f64(h + 9, double(img_w));       // intrinsic width
        put_f64(h + 17, double(img_h));      // intrinsic height
        put_be32(h + 25, img_w);             // imgW
        put_be32(h + 29, img_h);             // imgH
        put_be16(h + 33, 0);                 // errLen
        put_be32(h + 35, 0);                 // metaLen

        if (!write_full(kWorkerFD, resp_hdr, sizeof(resp_hdr)) ||
            !write_full(kWorkerFD, rgba.data(), rgba.size())) {
            return 1;
        }
    }
    return 0;
}
```

---

## 5. Python Render Worker Example (`fd 3`)

A Python worker using only the standard library (`socket`, `struct`) can serve
`ntmediabox.StartRenderHelper` requests to render plots or images with Pillow,
Matplotlib, or CairoSVG:

```python
#!/usr/bin/env python3
"""Confined ntmediabox RenderRequest/RenderResponse worker on fd 3."""
import socket
import struct

MSG_RENDER_REQ  = 0x20
MSG_RENDER_RESP = 0x21
FIXED_REQ_FMT   = ">IIIIQddddIII"  # 68 bytes
FIXED_RESP_FMT  = ">BIIddIIHI"      # 39 bytes
MAX_ERR_BYTES   = 1024
MAX_SIDE        = 8192
MAX_PIXELS      = 32 << 20


def recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise EOFError
        buf.extend(chunk)
    return bytes(buf)


def send_resp(
    sock: socket.socket,
    *,
    pages: int = 1,
    page: int = 1,
    width: float = 0.0,
    height: float = 0.0,
    img_w: int = 0,
    img_h: int = 0,
    rgba: bytes = b"",
    err: str = "",
    meta: bytes = b"",
    ended: bool = False,
) -> None:
    # Truncate on a character boundary: invalid UTF-8 is a protocol violation.
    err_bytes = err.encode("utf-8")[:MAX_ERR_BYTES].decode("utf-8", "ignore").encode("utf-8")
    flags = 1 if ended else 0
    hdr = struct.pack(
        FIXED_RESP_FMT,
        flags, pages, page, width, height, img_w, img_h, len(err_bytes), len(meta),
    )
    frame_len = 1 + len(hdr) + len(err_bytes) + len(meta) + len(rgba)
    sock.sendall(struct.pack(">IB", frame_len, MSG_RENDER_RESP))
    sock.sendall(hdr)
    if err_bytes:
        sock.sendall(err_bytes)
    if meta:
        sock.sendall(meta)
    if rgba:
        sock.sendall(rgba)


def serve() -> None:
    with socket.fromfd(3, socket.AF_UNIX, socket.SOCK_STREAM) as sock:
        while True:
            try:
                head = recv_exact(sock, 5)
            except EOFError:
                return
            frame_len, msg_type = struct.unpack(">IB", head)
            if msg_type != MSG_RENDER_REQ:
                return

            (kind_len,) = struct.unpack(">H", recv_exact(sock, 2))
            kind = recv_exact(sock, kind_len).decode("utf-8")
            (name_len,) = struct.unpack(">H", recv_exact(sock, 2))
            name = recv_exact(sock, name_len).decode("utf-8") if name_len else ""

            (
                page, width, height, dpi, max_pixels,
                rx, ry, rw, rh, flags, meta_len, data_len,
            ) = struct.unpack(FIXED_REQ_FMT, recv_exact(sock, 68))

            meta = recv_exact(sock, meta_len) if meta_len else b""
            data = recv_exact(sock, data_len) if data_len else b""

            # Replace with Pillow / Matplotlib / CairoSVG rendering:
            # The reply must fit the request (0 means the protocol maximum).
            w = min(width or MAX_SIDE, 64)
            h = min(height or MAX_SIDE, 64)
            if w * h > (max_pixels or MAX_PIXELS):
                send_resp(sock, err="requested pixel budget is too small")
                continue
            rgba = b"\x20\x60\xc0\xff" * (w * h)
            send_resp(
                sock,
                pages=1, page=max(page, 1),
                width=float(w), height=float(h),
                img_w=w, img_h=h, rgba=rgba,
            )


if __name__ == "__main__":
    serve()
```

### Launching a Python worker from Go (`StartRenderHelper`)

When launching `python3` under `StartRenderHelper`, include the resolved Python
prefix and worker script in `ReadPaths` and pass `-I -B` so Python runs in
isolated mode without attempting to write `.pyc` files:

```go
pol := ntmediabox.DefaultPolicy(pythonBin, pythonPrefix, workerScriptPath)
rc, helper, err := ntmediabox.StartRenderHelper(ntmediabox.HelperConfig{
	Policy:     pol,
	WorkerPath: pythonBin,
	WorkerArgs: []string{"-I", "-B", workerScriptPath},
})
```
