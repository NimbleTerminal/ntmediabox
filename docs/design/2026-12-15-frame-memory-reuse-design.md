# Frame memory reuse across worker and host — design

Date: 2026-12-15 · Status: approved 2026-12-15 (Evan); implemented

## Context and goal

Every video frame on the streaming media protocol currently allocates two frame-sized buffers:

1. **Worker (`writeMsg` in `pkg/mediabox/mediaproc.go`):** allocates a new `5 + n`-byte slice and copies the 24-byte frame header and all `w*h*4` pixel bytes into it before one `Write`.
2. **Host (`Client.read` in `pkg/mediabox/mediaproc.go`):** calls `image.NewRGBA` for every validated frame, reads the pixels into it, and hands ownership of that `*image.RGBA` to `onFrame` / `onFrameGen`.

At `720×1280` (`3,686,400` pixel bytes) and 30 fps, those two allocations alone turn over ~221 MB/s (and on iOS, where `ntcamera` runs `Serve` and `Client` in one process over a socketpair, the app pays for both). At `1920×1080` (`8,294,400` pixel bytes) and 30 fps, they turn over ~498 MB/s.

The goal is to eliminate the per-frame allocation and pixel copy in the worker transparently for all callers, and to let host callers opt into reusing a single frame buffer while keeping existing `Client` constructors unchanged.

---

## 1. Worker write path

### Single-writer check and error semantics

Writing a message in more than one `Write` call is safe only when no other goroutine can interleave writes on the same connection:

- **`Serve` (`pkg/mediabox/mediaproc.go`):** spawns one background goroutine that only calls `io.ReadFull(conn, ...)`. Every `Decoder` call and every outbound write (`msgStatus` and `msgFrame`) runs sequentially on `Serve`'s single main ticker loop goroutine. On any write error, `Serve` immediately returns `err`, ending the session. Even a single `Write` of a multi-megabyte buffer over a stream socket or pipe is split into multiple kernel writes underneath, so a mid-message failure leaves the byte stream unusable either way.
- **`Client` (`pkg/mediabox/mediaproc.go`):** serializes all outbound control writes under `c.wmu`, holding one write deadline across `writeMsg` and calling `c.die(err)` on failure.
- **`ServeRender` and `RenderClient.Do` (`pkg/mediabox/render.go`):** `ServeRender` runs a single sequential loop and exits on write error; `RenderClient.Do` serializes connection ownership via its single-token `c.turn` channel and closes the client on write error. Avoiding the `5 + n` concatenation buffer in `writeMsg` also removes per-call allocations and copies of up to 128 MiB (`MaxRenderPixels*4` in `writeRenderResp` and `MaxRenderDataBytes` in `writeRenderReq`).
- **Windows pipe path (`ntconfine` `helper_windows.go`):** `StartHelper` and `WorkerConn` wrap `os.Stdin`/`os.Stdout` (or `StdinPipe`/`StdoutPipe`) in a `pipeConn` backed by `*os.File` handles from `CreatePipe`. Windows anonymous pipes are byte streams, not message-framed sockets, and `Client.read` consumes messages with `io.ReadFull` (`5`-byte outer header, `24`-byte frame header, `w*h*4` pixel bytes). Two sequential `Write` calls produce the exact same byte stream on Windows pipes as one combined `Write`.

### Measured options

Three alternatives to the current `make([]byte, 5, 5+n)` + copy path were measured on `darwin/arm64` (Apple M5 Max, Go `CGO_ENABLED=0`) across three transports:

- **`*os.File` `AF_UNIX` `SOCK_STREAM` socketpair:** blocking writer fd and non-blocking reader fd, matching `ntconfine.WorkerConn()` (`fd 3`) and `Helper.Conn` on Unix.
- **`pipeConn` (`*os.File` pipe):** anonymous OS pipe wrapped in a plain `io.ReadWriteCloser` (no `net.buffersWriter`), matching the Windows pipe path.
- **`*net.UnixConn` socketpair:** non-blocking `net.Conn` supporting `net.Buffers` (`writev`).

Note on Go escape analysis: passing a stack-allocated header slice (`var hdr [128]byte`) to an `io.Writer.Write` interface method causes `hdr` to escape to the heap (`128 B / 1 alloc` per call). Holding the small header buffer on a struct owned by the writer loop (`type msgWriter struct { hdr [128]byte }`) keeps steady-state writes at `0 B / 0 allocs`. Likewise, `net.Buffers` allocates `125 B / 3 allocs` per call unless its slice backing and header array are held in a reused struct (`net.Buffers (reused)` below).

| Transport & size | Option | Kernel write syscalls / frame | Time / frame | Allocs / frame | Extra worker RAM |
| --- | --- | --- | --- | --- | --- |
| `*os.File` `fd 3` `720×1280` | Current (`make` + copy) | 1 (`write`) | 2.87 ms | 3,694,594 B / 1 alloc | 3.7 MB transient |
| `*os.File` `fd 3` `720×1280` | **A: `msgWriter` (`29 B` + `rgba`)** | **2 (`write`)** | **2.68 ms** | **0 B / 0 allocs** | **128 B** |
| `*os.File` `fd 3` `720×1280` | B: `net.Buffers` / reused | 3 (`write` fallback) | 2.74 / 2.75 ms | 125 B (3) / 0 B (0) | 0–64 B |
| `*os.File` `fd 3` `720×1280` | C: Reused frame scratch + copy | 1 (`write`) | 2.83 ms | 0 B / 0 allocs | 3.7 MB retained |
| `pipeConn` `720×1280` | Current (`make` + copy) | `Write` × 1 | 0.71 ms | 3,694,593 B / 1 alloc | 3.7 MB transient |
| `pipeConn` `720×1280` | **A: `msgWriter` (`29 B` + `rgba`)** | **`Write` × 2** | **0.52 ms** | **0 B / 0 allocs** | **128 B** |
| `pipeConn` `720×1280` | B: `net.Buffers` / reused | `Write` × 3 (fallback) | 0.52 / 0.51 ms | 125 B (3) / 0 B (0) | 0–64 B |
| `pipeConn` `720×1280` | C: Reused frame scratch + copy | `Write` × 1 | 0.60 ms | 0 B / 0 allocs | 3.7 MB retained |
| `*net.UnixConn` `720×1280` | Current (`make` + copy) | ~901 (`write`, 8 KiB `SO_SNDBUF`) | 0.91 ms | 3,694,593 B / 1 alloc | 3.7 MB transient |
| `*net.UnixConn` `720×1280` | **A: `msgWriter` (`29 B` + `rgba`)** | **~902 (`write`)** | **0.81 ms** | **0 B / 0 allocs** | **128 B** |
| `*net.UnixConn` `720×1280` | B: `net.Buffers` / reused | ~901 (`writev`) | 0.82 / 0.83 ms | 125 B (3) / 0 B (0) | 0–64 B |
| `*net.UnixConn` `720×1280` | C: Reused frame scratch + copy | ~901 (`write`) | 0.90 ms | 0 B / 0 allocs | 3.7 MB retained |
| `*os.File` `fd 3` `1920×1080` | Current (`make` + copy) | 1 (`write`) | 5.91 ms | 8,298,498 B / 1 alloc | 8.3 MB transient |
| `*os.File` `fd 3` `1920×1080` | **A: `msgWriter` (`29 B` + `rgba`)** | **2 (`write`)** | **5.84 ms** | **0 B / 0 allocs** | **128 B** |
| `*os.File` `fd 3` `1920×1080` | B: `net.Buffers` / reused | 3 (`write` fallback) | 5.90 / 6.07 ms | 125 B (3) / 0 B (0) | 0–64 B |
| `*os.File` `fd 3` `1920×1080` | C: Reused frame scratch + copy | 1 (`write`) | 6.44 ms | 0 B / 0 allocs | 8.3 MB retained |
| `pipeConn` `1920×1080` | Current (`make` + copy) | `Write` × 1 | 1.53 ms | 8,298,500 B / 1 alloc | 8.3 MB transient |
| `pipeConn` `1920×1080` | **A: `msgWriter` (`29 B` + `rgba`)** | **`Write` × 2** | **1.31 ms** | **0 B / 0 allocs** | **128 B** |
| `pipeConn` `1920×1080` | C: Reused frame scratch + copy | `Write` × 1 | 1.37 ms | 0 B / 0 allocs | 8.3 MB retained |
| `*net.UnixConn` `1920×1080` | Current (`make` + copy) | ~2,023 (`write`) | 2.08 ms | 8,298,496 B / 1 alloc | 8.3 MB transient |
| `*net.UnixConn` `1920×1080` | **A: `msgWriter` (`29 B` + `rgba`)** | **~2,026 (`write`)** | **1.90 ms** | **0 B / 0 allocs** | **128 B** |
| `*net.UnixConn` `1920×1080` | B: `net.Buffers` / reused | ~2,023 (`writev`) | 1.98 / 1.94 ms | 125 B (3) / 0 B (0) | 0–64 B |

### Decision: Option A (`msgWriter` with `[128]byte` header buffer + direct payload writes)

- `msgWriter` writes the 5-byte `[u32 len][u8 typ]` prefix into `mw.hdr[:5]`, copies as many leading payload slices as fit into `mw.hdr[5:]` (`5 + 24 = 29` bytes for `msgFrame`; `5 + 39 = 44` bytes for `msgRenderResp`; typical `msgStatus` and control messages fit completely in one `Write`), flushes `mw.hdr[:used]`, and writes any remaining payload slices (`rgba`, `RenderResponse` pixels, `RenderRequest.Data`) directly without copying.
- Neither `*os.File` (`fd 3` on Unix) nor `pipeConn` (Windows pipes) implements `net`'s unexported `buffersWriter` interface, so `net.Buffers` falls back to three `Write` calls instead of two while pulling `net` into `pkg/mediabox`. Even on `*net.UnixConn`, `AF_UNIX` `SOCK_STREAM` socket buffers (`8 KiB` default on macOS) dominate syscall count, and `msgWriter` matches or beats `net.Buffers` without `[]syscall.Iovec` bookkeeping.
- Option C keeps a second full-frame buffer resident in the worker (up to 64 MiB on streaming video, 128 MiB if shared with render) and pays a full userspace `memcpy` on every frame.
- In `Serve`, also reuse a `statusBuf []byte` via `appendStatus(statusBuf[:0], s)` so playback ticks that send an updated `Status` alongside a `Frame` perform zero allocations per tick.

---

## 2. Decoder buffer lifetime

Because `Serve` now writes straight from the `rgba` slice returned by `Decoder.Frame(w, h)`, `Serve` finishes reading `rgba` before `conn.Write` returns on that tick and never retains or mutates `rgba`.

`Decoder.Frame` (and `USAGE.md` §2) documents this guarantee explicitly: `Serve` has finished reading `rgba` before calling `Frame` or any other `Decoder` method again, so a `Decoder` may reuse or overwrite the backing buffer on the next call.

---

## 3. Host API

### Lent frames vs returned frames (`Recycle`)

Measured `copy(dst, src)` time for a caller that needs to retain a frame past `OnFrame` (`darwin/arm64`, `0 B / 0 allocs`):

- `720×1280` (`3,686,400` B): **57 µs** (0.17% of a 33.3 ms 30 fps frame budget)
- `1920×1080` (`8,294,400` B): **127 µs** (0.38% of a 33.3 ms 30 fps frame budget)

| Property | Lent frames (`LendFrames: true`) | Returned frames (`c.Recycle(img)`) |
| --- | --- | --- |
| Lifetime rule | Lexical: valid only until `OnFrame` returns on the reader goroutine | Cross-goroutine: caller owns `img` until it calls `c.Recycle(img)` |
| Bug mode on misuse | Deterministic race under `-race` if read asynchronously after return; simple to audit | Silent pixel corruption or race if `img` is read or recycled twice after `Recycle` |
| Buffers held by `Client` | 1 buffer (`<= maxW*maxH*4`) + 1 `image.RGBA` header | Bounded pool of `K` buffers + size-mismatch drop/eviction rules |
| Cost when caller keeps frame | One `copy` into caller's reused buffer (~57 µs at 720p, ~127 µs at 1080p) | None while pool hits |

**Recommendation: lent frames** via `ClientOptions` and `NewClientWithOptions` in `pkg/mediabox`, re-exported in root `ntmediabox` together with `StartMediaHelperWithOptions`.

### Proposed types and constructors

In `nimbleterminal.dev/ntmediabox/pkg/mediabox`:

```go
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

	// OnKill is invoked at most once when Close is called, when an outbound
	// command write fails, or when the reader encounters EOF, an I/O error, or
	// a protocol violation. Unlike OnStatus and OnFrame, OnKill runs on
	// whichever goroutine first terminates the client (potentially concurrently
	// with OnStatus or OnFrame) and must not wait on Dead() or call Close or
	// command methods on the Client (Err and Gen are safe).
	OnKill func()

	// LendFrames opts into reusing a single pixel buffer and image.RGBA
	// header across frames instead of allocating a fresh *image.RGBA per
	// frame. When true, Frame.Image and Frame.Image.Pix are borrowed and
	// valid only until OnFrame returns.
	LendFrames bool
}

// NewClientWithOptions starts reading from conn with the behavior configured
// by opts. opts.OnStatus and opts.OnFrame are serialized on the reader
// goroutine and must not block; see ClientOptions.OnKill for OnKill
// concurrency and reentrancy rules.
// Frame ownership is governed by opts.LendFrames; see ClientOptions.
func NewClientWithOptions(conn io.ReadWriteCloser, opts ClientOptions) *Client
```

Re-exported in root `nimbleterminal.dev/ntmediabox` (`mediaproc.go`):

```go
type ClientOptions = mediabox.ClientOptions

func NewClientWithOptions(conn io.ReadWriteCloser, opts ClientOptions) *Client

// StartMediaHelperWithOptions starts a confined worker process via StartHelper
// and returns a Client configured by opts and wired to kill and reap the
// worker (before invoking opts.OnKill, if non-nil) when closed or when a
// protocol violation, I/O error, or EOF occurs.
func StartMediaHelperWithOptions(cfg HelperConfig, opts ClientOptions) (*Client, *Helper, error)
```

Existing constructors (`NewClient`, `NewClientWithGen`, `NewClientWithKill`, `StartMediaHelper`) keep `LendFrames: false` with no change in behavior; their doc comments and `USAGE.md` state explicitly that `onFrame` owns the delivered `*image.RGBA`.

### Steady-state zero-allocation detail and `ntcamera` / audio fit

- **Reusing `image.RGBA` as well as `Pix`:** Passing a freshly constructed `&image.RGBA{...}` to an indirect `func(Frame)` callback escapes the 24-byte `image.RGBA` struct header to the heap on every frame. Storing `frameImg image.RGBA` alongside `frameBuf []byte` on `Client` and passing `&c.frameImg` keeps steady-state lent-frame delivery at **`0 allocs/op, 0 B/op`**. For each frame of validated size `w × h`, `need := int(w) * int(h) * 4`, `pix := c.frameBuf[:need:need]` (`len == cap == w*h*4`), `Stride == int(w)*4`, and `Rect == image.Rect(0, 0, int(w), int(h))`.
- **`ntcamera` adoption note:** Because `LendFrames` is a boolean on `ClientOptions`, `ntcamera.Session` can construct its client in one place with `LendFrames: !hasFrameCallback`. Because `Frame.Image` is tightly packed (`Stride == w*4`, `len(Pix) == w*h*4`, origin `(0, 0)`), `Session` can copy `f.Image.Pix` into its slot buffer with a single `copy` and record `w, h` (it must not store the `f.Image` pointer itself, since `c.frameImg` is overwritten on the next frame).
- **Fit with the proposed audio design (`2026-11-29-ntmediabox-audio-design.md`):** On the worker side, the audio design keeps its 10 ms PCM drain on `Serve`'s single main loop goroutine, and `msgWriter` (`[128]byte` header buffer) writes `msgAudio` (`5 + 29 = 34`-byte header + PCM slice) and `msgFrameTimed` (`5 + 32 = 37`-byte header + RGBA slice) without allocation or changes. On the host side, `ClientOptions`, `NewClientWithOptions`, and `StartMediaHelperWithOptions` use the same names and signatures proposed in §5.1 of the audio design so `OnTimedFrame` and `AudioSink` can be added directly to `ClientOptions`.

---

## 4. Hostile-peer validation and `SECURITY.md`

- Every pre-allocation check in `Client.read` runs before `c.frameBuf` is allocated or grown:
  1. `1 + frameHeader <= n <= 1 + frameHeader + MaxFrameSide*MaxFrameSide*4`
  2. `1 <= w <= uint32(maxW)` and `1 <= h <= uint32(maxH)`
  3. `uint64(n) == 1 + frameHeader + uint64(w)*uint64(h)*4`
- On a protocol violation, `Client.read` terminates with `ErrProtocol` without touching `c.frameBuf`. `c.frameBuf` only ever grows to a validated `w*h*4 <= maxW*maxH*4 <= 64 MiB`.
- `FuzzClientRead` and the hostile-peer tests run against both owned-frame and lent-frame clients.
- `SECURITY.md` line 55 (rendered by `renderMediaBounds` in `securitydoc_test.go`) is updated from `"checked before image.NewRGBA"` to `"checked before pixel memory is allocated or grown"` and regenerated with `task security-doc`.

---

## 5. Memory held by a lent-frame `Client`

`c.frameBuf` and `c.frameImg` are touched only by `Client.read`'s goroutine (no mutex):

- **Buffer growth:** when a validated frame requires more than `cap(c.frameBuf)`, `Client.read` clears `c.frameImg = image.RGBA{}` and `c.frameBuf = nil` before calling `make([]byte, need)` so a peer stalling mid-frame cannot keep both the previous buffer and the new buffer reachable at once (capping retained pixel memory at 64 MiB, never 128 MiB).
- **`Resize` to a smaller box:** retains `c.frameBuf`. Frames at the earlier `(maxW, maxH)` may still be in flight (`TestFrameSizeAcrossResize`), and interactive resizing or orientation flips (`720×1280` ↔ `1280×720`) should not reallocate frame buffers.
- **`Stop` (`msgClose`):** retains `c.frameBuf`. `Stop` keeps the worker alive for a subsequent `Open` on the same `Client`, and frames from the prior generation may still arrive before `msgClose` is processed.
- **`Close` (or EOF, I/O error, or `ErrProtocol`):** releases `c.frameBuf`. `Client.read` clears `c.frameBuf = nil` and `c.frameImg = image.RGBA{}` in its `defer` when exiting, so a closed `*Client` retained to inspect `Dead()` or `Err()` does not hold up to 64 MiB of pixel memory.

---

## 6. Benchmarks (`pkg/mediabox`)

Measured on `darwin/arm64` (Apple M5 Max, `CGO_ENABLED=0`, median of 3 runs via `go -C pkg/mediabox test -bench ... -benchmem -count=3 .`). `BenchmarkServeFrame*` drives a full `Serve` tick emitting both an advancing `Status` and a `Frame` from a buffer-reusing `Decoder` into an in-memory connection sink so framing, allocation, and pixel-copy overhead are isolated from kernel socket throughput (see §1 for `*os.File` `fd 3`, pipe, and `*net.UnixConn` transport numbers):

| Benchmark | Before (time / op) | Before (B / op, allocs / op) | After (time / op) | After (B / op, allocs / op) |
| --- | --- | --- | --- | --- |
| `BenchmarkServeFrame720x1280` | 123.0 µs | 3,694,707 B / 3 allocs | **0.35 µs** (`351 ns`) | **0 B / 0 allocs** |
| `BenchmarkServeFrame1920x1080` | 250.5 µs | 8,298,617 B / 3 allocs | **0.35 µs** (`348 ns`) | **0 B / 0 allocs** |
| `BenchmarkClientReadOwned720x1280` | 110.3 µs | 3,686,489 B / 3 allocs | 118.4 µs | 3,686,476 B / 2 allocs |
| `BenchmarkClientReadOwned1920x1080` | 245.6 µs | 8,298,589 B / 3 allocs | 243.8 µs | 8,298,571 B / 2 allocs |
| `BenchmarkClientReadLent720x1280` | *(n/a — owned only)* | *(3,686,489 B / 3 allocs)* | **53.1 µs** | **0 B / 0 allocs** |
| `BenchmarkClientReadLent1920x1080` | *(n/a — owned only)* | *(8,298,589 B / 3 allocs)* | **125.7 µs** | **0 B / 0 allocs** |
