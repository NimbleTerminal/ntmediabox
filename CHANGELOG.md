# `ntmediabox` CHANGELOG

Versions are those of the root module. `pkg/mediabox` is tagged separately
(`pkg/mediabox/vX.Y.Z`) and released in lockstep with it.

## v0.8.0 (2026-12-30)

### Changed

- **Requires Go 1.27**, up from 1.26, in both modules.
- **Requires `ntconfine` v0.5.0.** `Policy` gains its `Speaker` field, sound output
  for a macOS worker.

## v0.7.0 (2026-12-27)

### Added

- **`StreamRequest.Live`: a host can say that a stream is live.** It tells the worker's
  decoder that the bytes have no end and that the newest picture and sound matter more
  than every one. A decoder may ignore it. It travels as one more byte of flags at the end
  of the stream-open message, sent only when a flag is set, so a stream that is not live is
  opened with the same bytes as before. A worker ends the connection on a stream-open
  message of any other length or with any other bit. A worker built before v0.7.0 does so
  when it is asked for a live stream, so ship the worker with its host.

## v0.6.0 (2026-12-26)

### Added

- **Timed sound from a stream, in sessions of the new kind `KindAV`.** A worker whose
  `StreamDecoder` also implements `AudioDecoder` gives the sound of the stream it plays;
  the host gets it through `ClientOptions.OnAudioState` (what sound the stream has, or why
  it has none) and `ClientOptions.OnAudio` (a chunk of 16-bit samples with its time on the
  clock of `Status.Position`). `Serve` asks for the sound that is due before it asks for
  the status, so a stream's last sound comes before the word that it has ended. A
  decoder's mistake ends that stream's sound with a reason, not the connection. Sessions
  of `KindVideo` refuse both sound messages, as before. The bounds (`AudioSampleRate`,
  `MaxAudioChannels`, `MaxAudioChunkFrames`) are exported and listed in `SECURITY.md`.

### Changed

- **`task release` cuts a release.** It tags `pkg/mediabox`, pins it in the root module,
  runs the checks, commits and tags the root. It never pushes; it prints the push
  commands.

## v0.5.0 (2026-12-23)

### Added

- **`Client.OpenStream`: a host can send media as bytes while they arrive**, instead of
  staging a file. A worker plays them if its decoder implements `StreamDecoder`. At most
  `StreamWindowBytes` (4 MiB) is sent without the worker's acknowledgement, and the bytes
  bypass the worker's command queue, so commands never wait behind media. `StreamRequest`,
  `Stream`, `ErrStreamClosed` and `MaxStreamChunkBytes` come with it. A worker built
  before v0.5.0 ends the connection when a host opens a stream.

## v0.4.0 (2026-12-15)

### Added

- **`ClientOptions.LendFrames`: a host can have frames written into one reused buffer.**
  With `NewClientWithOptions` or `StartMediaHelperWithOptions` and `LendFrames`, `Client`
  reuses one pixel buffer and one `image.RGBA` for every frame, so `OnFrame` must copy
  what it keeps. The buffer grows only after a frame's size and byte length have been
  checked, and the old one is released before a larger one is made. The existing
  constructors still deliver a new `*image.RGBA` for each frame.

### Changed

- **`Serve` and `ServeRender` write frames and rasters without copying them first.** A
  steady round that sends a status and a frame allocates nothing. `Serve` finishes reading
  the bytes that `Decoder.Frame` returned before it calls the decoder again.
- **The documents say which callbacks may run at the same time.** `OnStatus` and `OnFrame`
  run one after another on the reader goroutine. `OnKill` may run beside them, from
  `Close` or a failed command, and must not wait on `Dead()` or call `Close` or a command
  on the `Client`.

## v0.3.0 (2026-12-11)

### Breaking

- **The test switch `NTMEDIABOX_REQUIRE_SANDBOX` is now `NT_REQUIRE_SANDBOX`**, the name
  the NimbleTerminal libraries share. The old name is no longer read.

### Added

- **The confinement helpers of `ntconfine` v0.4.0 are re-exported**: `ErrCgoStage`,
  `HideCommandLine` and `MetadataAvailable`, and through the type aliases `Helper.Wait`
  and the new fields of `Policy`, `Support` and `HelperConfig`.

### Changed

- **Requires `ntconfine` v0.4.0.** Read its changelog for what changed in confinement
  since v0.2.0, the kernel calls it now refuses included.

## v0.2.0 (2026-11-11)

### Security

- **The host refuses a render answer whose width or height is not a number, is infinite
  or is negative**, as a protocol violation.
- **Text from a worker is sanitized whole.** Complete escape sequences (CSI, OSC, DCS, SOS,
  PM, APC and nF, in their 7-bit and C1 forms), bidi marks and line and paragraph
  separators are removed, and tabs become spaces. An unterminated string sequence is
  dropped only to the end of its line.
- **A worker's error never reads as success.** An error that sanitizes to nothing is
  replaced with a placeholder.
- **A worker checks its own decoder.** `Serve` reports a frame of the wrong size, a short
  buffer, or a frame returned with an error as a `Failed` status instead of sending it.
  `ServeRender` turns an image beyond the request's limits, or one with a size that is not
  finite, into an error answer and keeps serving.

### Breaking

- **Tabs in `Status.CaptionText` arrive as spaces.**
- **A worker's error string may be up to 1024 bytes**, the value the wire specification
  already stated; the limit was 512. A host built from v0.1.0 rejects the longer strings,
  so do not pair a v0.2.0 worker with a v0.1.0 host.

### Added

- **`*RenderError`** is the type of an error that a worker reports, and
  `RenderClient.Err()` records the error with which a worker ended its session.
- **The wire bounds are exported** (`MaxErrBytes`, `MaxTracks`, `MaxCaptions` and the
  others), from `pkg/mediabox` and from the root package.
- **The bounds tables in `SECURITY.md` are rendered from the code** and checked by
  `TestSecurityDocInSync` (`task security-doc`). `TestUsageDocStatesEnforcedLimits` checks
  the limits that `USAGE.md` states.

### Changed

- **Requires `ntconfine` v0.2.0 and `pkg/mediabox` v0.2.0**, and the tests run against
  those pinned versions, which are what a consumer gets.

### Fixed

- **`RenderClient.Do` returns when its context ends**, also while it waits behind another
  request, and no longer closes a client whose worker is healthy.
- The examples in `USAGE.md`: `fr.Image`, error strings cut at a UTF-8 boundary in the
  Python worker, and request limits honoured by the C++ and Python workers.

## v0.1.0 (2026-11-03)

Initial release: the media protocol (`Client`, `Serve`, `StartMediaHelper`) and the render
protocol (`RenderClient`, `ServeRender`, `StartRenderHelper`) between a host and a worker
confined by `ntconfine`, and the standalone module `pkg/mediabox` with both protocols and
no confinement.
