# Security Policy & Perimeter (`ntmediabox`)

This document describes the security perimeter of `ntmediabox`
(`nimbleterminal.dev/ntmediabox` and `nimbleterminal.dev/ntmediabox/pkg/mediabox`),
how it combines OS subprocess confinement (`ntconfine`) with hostile-peer wire
validation, and the invariants that human reviewers and coding agents must
preserve.

## Reporting a Vulnerability

Please **do not** report security vulnerabilities in public GitHub issues.
Send reports privately to **`security@neomantra.net`** with a description of the
issue, affected platform, and a minimal reproduction.

---

## 1. Threat Model & Two-Layer Defense

`ntmediabox` isolates risky media and document decoders (`libmpv`, `ffmpeg`,
PDFium, SVG/image/font rasterizers) from the host TUI or server process using
two independent boundaries:

1. **OS Process Confinement (via [`ntconfine`](https://github.com/NimbleTerminal/ntconfine)):**
   The worker runs in a separate OS-confined subprocess (`landlock+seccomp` on
   Linux, `sandbox-exec` with `dyld-support.sb` on macOS, fail-closed on
   unsupported platforms unless `AllowUnsandboxed: true`). If a malicious media
   or document file exploits a memory-safety bug in the decoder, the OS blocks
   it from reading `$HOME` or `/etc`, opening network sockets, accessing
   `/dev/tty`, or signaling the host.
2. **Hostile-Peer Wire Validation (`pkg/mediabox`):**
   Even after a worker is compromised inside its OS sandbox, it still holds `fd 3`
   connected to the host. `Client` and `RenderClient` therefore **treat every
   byte arriving from the worker as hostile**:
   - Every length prefix, string length, and image dimension is checked against
     hard upper bounds **before** allocating memory.
   - Every worker string destined for UI/status display is validated as UTF-8
     and stripped of terminal control sequences and Unicode bidi overrides.
   - Any protocol violation (`ErrProtocol`) or request timeout (`ctx.Done()`)
     immediately closes the socket and kills and reaps the worker process group.

---

## 2. Hard Wire Bounds & Pre-Allocation Checks

 All multi-byte integers on the wire are big-endian, with `[u32 length][u8 type][payload]`
framing (`length == 1 + len(payload)`).

### Streaming Media Protocol (`Client` / `Serve`)

<!-- BEGIN GENERATED:media-bounds (edit the code, then run `task security-doc`) -->
| Bound | Constant | Invariant enforced before allocation |
| --- | --- | --- |
| Control message size | `MaxControlBytes = 32768` | `1 <= n <= MaxControlBytes` on every non-frame message |
| Video frame dimensions | `MaxFrameSide = 4096` | `1 <= w <= maxW <= MaxFrameSide` and `1 <= h <= maxH <= MaxFrameSide`, where `maxW`/`maxH` are the largest sizes the host has requested |
| Video frame byte length | `FrameHeaderBytes = 24` | `uint64(n) == 1 + 24 + uint64(w)*uint64(h)*4`, checked before pixel memory is allocated or grown |
| Filename / kind length | `MaxNameBytes = 255` | Bare filename only: no `/`, `\`, `:`, `.`, `..`, leading `-`, or control characters |
| Sidecar captions per open | `MaxCaptions = 16` | Larger counts and trailing unparsed bytes are rejected |
| Caption tracks per status | `MaxTracks = 32` | Larger counts and trailing unparsed bytes are rejected |
| Track / caption field length | `MaxTrackFieldBytes = 128` | Longer fields are rejected; worker-supplied fields are sanitized |
| Caption text | `MaxCaptionTextBytes = 4096` | Must be valid UTF-8; sanitized |
| Error text | `MaxErrBytes = 1024` | Must be valid UTF-8; sanitized |
| Stream bytes per message | `MaxStreamChunkBytes = 16384` | Checked by the worker; empty and larger chunks are rejected |
| Stream bytes in flight | `StreamWindowBytes = 4194304` (4 MiB) | The host sends no more than this unacknowledged, and the worker rejects more. The host rejects an acknowledgement that goes backwards, exceeds the bytes sent, or names a stream it did not open |
| Sound format | `AudioSampleRate = 48000`, `MaxAudioChannels = 2` | Only in `KindAV` sessions; another rate or more channels are rejected |
| Sound per message | `MaxAudioChunkFrames = 4096`, `AudioHeaderBytes = 29` | `1 <= frames <= maxFrames <= MaxAudioChunkFrames` and `n == 1 + 29 + frames*channels*2`, checked before sample memory is allocated or grown |
<!-- END GENERATED:media-bounds -->

### Document, Vector & Still-Image Protocol (`RenderClient` / `ServeRender`)

<!-- BEGIN GENERATED:render-bounds (edit the code, then run `task security-doc`) -->
| Bound | Constant | Invariant enforced before allocation |
| --- | --- | --- |
| Raster dimensions | `MaxRenderSide = 8192` | `1 <= imgW <= maxW <= MaxRenderSide` and `1 <= imgH <= maxH <= MaxRenderSide` |
| Raster pixel budget | `MaxRenderPixels = 33554432` (128 MiB RGBA) | `uint64(imgW)*uint64(imgH) <= maxPixels <= MaxRenderPixels` |
| Request input bytes | `MaxRenderDataBytes = 134217728` (128 MiB) | `dataLen <= MaxRenderDataBytes` |
| Structured metadata bytes | `MaxRenderMetaBytes = 16777216` (16 MiB) | `metaLen <= MaxRenderMetaBytes` |
| Error text | `MaxErrBytes = 1024` | `errLen <= MaxErrBytes`; must be valid UTF-8; sanitized |
| Exact response size | `RenderRespHeaderBytes = 39` | `uint64(n) == 1 + 39 + errLen + metaLen + uint64(imgW)*uint64(imgH)*4`, checked before `Meta` or `Image` is allocated |
| Intrinsic dimensions | `Width`, `Height` (`float64`) | Must be finite and `>= 0` |
<!-- END GENERATED:render-bounds -->

The tables above are rendered from the exported constants in `pkg/mediabox` by
`TestSecurityDocInSync`, which fails when they drift.

---

## 3. Terminal Escape & Bidi Sanitization

A compromised worker must never be able to inject terminal escape sequences or
Trojan-Source bidi overrides into the host terminal:

- **`Status.Err`, `Status.CaptionText`, `Track.{ID,Label,Language,Kind}`, and `RenderResponse.Err`:**
  Validated as UTF-8 (`utf8.ValidString`) and passed through `sanitizeWorkerString`:
  - Removes whole escape sequences: CSI, OSC, DCS, SOS, PM, APC, and nF /
    two-byte `ESC` sequences, in both 7-bit (`ESC`-prefixed) and 8-bit C1 forms.
    An unterminated string sequence is dropped only to the end of its line.
  - Removes all remaining C0 controls (`< 0x20`), `DEL` (`0x7f`), and C1
    controls (`U+0080..U+009F`). `\n` is kept only in `CaptionText`; `\t` becomes
    a space.
  - Removes line/paragraph separators (`U+2028`, `U+2029`) and Unicode bidi
    marks, embeddings, overrides, and isolates (`U+200E`, `U+200F`, `U+061C`,
    `U+202A..U+202E`, `U+2066..U+2069`).
  - An error string that is non-empty on the wire but sanitizes to nothing is
    replaced with a fixed placeholder, so a failure never reads as success.
- **`RenderResponse.Meta`:**
  Returned as raw untrusted bytes (`<= MaxRenderMetaBytes`) for structured
  machine parsing (e.g., JSON layout/hit-test metadata). Hosts **must not**
  write `Meta` bytes directly to a terminal without sanitizing any extracted
  strings first.

---

## 4. Path Traversal & Generation Integrity

- **Bare filenames only (`isBareFilename`):**
  Both `Client.Open`/`OpenMedia` (on the host) and `parseOpen` (in the worker)
  reject any media or caption `Name` that is empty, `.`, `..`, contains `/` or
  `\`, or contains control characters. The worker resolves bare filenames inside
  its pre-staged media directory and checks that the target is a regular file
  with no symlink traversal outside that directory.
- **Monotonic command generations (`Gen`):**
  `Client` increments an atomic `uint64` generation counter on every state-changing
  command (`Open`, `OpenMedia`, `OpenStream`, `Seek`, `SelectTrack`,
  `SetCaptionOverlay`, `Stop`). The worker echoes its active `gen` in every `Status` and `Frame`
  header so the host can deterministically discard stale frames and statuses
  that were already in flight before a seek or file switch.
- **Sound has the generation of its stream:**
  In a `KindAV` session, sound of a stream that has been replaced is read and
  dropped. Sound of a stream that was never opened, before the stream's sound
  state, or after a state that said there is none ends the connection, as does a
  sequence that does not rise. Times are the worker's claim and are passed on
  even when they jump: whoever plays the sound has to cope with that.
- **Streams carry bytes, not names:**
  `OpenStream` hands the worker media bytes and no path or URL, so the worker
  needs no access beyond its socket to play them. The host chooses and fetches
  what it sends.
- **Immediate kill on timeout or protocol error:**
  `StartMediaHelper` and `StartRenderHelper` wire `onKill` to `Helper.Close()`.
  If the worker violates the wire protocol (`ErrProtocol`) or if a
  `RenderClient.Do(ctx, req)` call is cancelled by `ctx.Done()`, the client
  closes the connection and `Helper.Close()` sends `SIGKILL` to the worker's
  process group and reaps the child. A `Do` whose context ends while it is
  still queued behind another request has sent nothing, so it returns the
  context error and leaves the worker running.

---

## 5. Invariant Checklist for Humans and Coding Agents

When modifying `ntmediabox`, verify every item below:

- [ ] **Zero external third-party dependencies:** `nimbleterminal.dev/ntmediabox`
      depends only on `nimbleterminal.dev/ntconfine`,
      `nimbleterminal.dev/ntmediabox/pkg/mediabox`, and the Go standard library
      (`CGO_ENABLED=0`), and never imports `goffi`, `ntvideo`, `ntbrowser`, or
      Bubble Tea.
- [ ] **Standalone `pkg/mediabox`:** `nimbleterminal.dev/ntmediabox/pkg/mediabox`
      depends only on the Go standard library (`CGO_ENABLED=0`) under its MIT
      license.
- [ ] **Hostile helper output:** Never allocate or grow a slice or `image.RGBA`
      from a worker-supplied length or `w, h` pair until all bounds and exact
      `uint64` byte-count equations are verified.
- [ ] **Worker-side self-checks:** `Serve` and `ServeRender` must keep turning
      out-of-bounds decoder or handler output into a reported error, so an
      honest worker bug is never indistinguishable from a hostile peer.
- [ ] **Documented bounds:** Change a wire bound in `pkg/mediabox`, then run
      `task security-doc`; never edit the generated tables by hand.
- [ ] **Fuzz coverage:** Any change to wire encoding or parsing must keep
      `FuzzParseStatusAndOpen`, `FuzzSanitizeAndTruncateUTF8`, `FuzzServeRead`,
      `FuzzRenderClientResp`, `FuzzClientRead`, and `FuzzClientAudio` passing.
- [ ] **Preflight gate:** Run `task ci` before committing.
