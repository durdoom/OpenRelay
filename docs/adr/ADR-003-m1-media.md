# ADR-003: M1 media approach — JPEG frames over a WebRTC DataChannel

Status: accepted (M1)
Date: 2026-12-10

## Context

M1 delivers the view-only remote desktop path: the agent captures its screen,
the controller (browser) displays it. The signaling relay (ADR-001) is done;
what is missing is the media decision:

1. Which WebRTC implementation? (server and agent are Go; controller is a
   browser.)
2. Which video codec/pipeline, given the hard requirement of a **single
   static binary** built with `CGO_ENABLED=0`?

## Decision

- **WebRTC via pion/webrtc v4** in the agent (pure Go, actively maintained).
  The controller is the browser's native `RTCPeerConnection`.
- **Media transport for M1: WebRTC DataChannel carrying chunked JPEG
  frames** (order-preserving, reliable). Frame = JPEG (Go stdlib
  `image/jpeg`, quality ~70, configurable) split into 16 KiB chunks with a
  13-byte binary header:
  `[u32 seq][u8 flags(first=1,last=2)][u16 chunkIdx][u16 chunkCount][u16 dataLen]`.
  The controller reassembles by `seq` and paints onto a canvas.
- **Interim session auth: pairing PIN.** The agent prints a PIN (or takes
  `-pin`); the controller includes it in the offer payload; the agent
  compares it in constant time before accepting. This is a stopgap for the
  view-only LAN demo — M3 replaces it with per-device argon2id passwords
  (ADR-002). Without *some* gate, "view-only" would mean anyone on the LAN
  can watch the screen, which crosses a privacy line we are not willing to
  ship even in M1.
- **Screen capture: `kbinani/screenshot`** (pure Go; GDI on Windows, X11 on
  Linux, Quartz on macOS). Primary display, full frame, default 15 fps
  (`-fps`), backpressure by dropping frames when the DataChannel
  `bufferedAmount` exceeds ~2 MiB.

## Alternatives considered

- **Pion video track with H264/VP8**: the obvious "proper WebRTC" shape, but
  every viable encoder (libvpx, openh264, x264, NVENC) is C code: CGO, or a
  dynamically loaded library — both break the single-static-binary
  requirement today. Revisit in M2/M4 with an explicitly optional,
  separately-built flavor (ADR to follow when attempted).
- **MJPEG over an RTP video track**: browsers do not decode RTP MJPEG; a
  datachannel would still be needed for the JS-side decode path. No gain
  over plain datachannel framing, more protocol work.
- **WebSocket streaming (no WebRTC)**: simplest, but loses DTLS-SRTP-grade
  transport encryption, congestion control, and the P2P path that M2+ needs
  for input latency. WebRTC from the start keeps the M2 control path on the
  same transport.

## Consequences

- LAN bandwidth at 1080p/15fps/q70 ≈ 30–60 Mbps — acceptable for the
  view-only LAN target; WAN use waits for a real video codec (M2+).
- Capture+encode costs ~30–50% of one core at the default rate on a 1080p
  Windows host (measured in M1 tests); `-fps` and `-jpeg-quality` exist for
  weaker machines.
- The controller must reassemble chunks in JS — ~40 lines, unit-logic kept
  simple (ordered+reliable channel means no loss handling).
- Frame drops under backpressure are expected and preferred over latency
  growth; the seq counter makes them visible to the controller.
- The PIN is in-memory only, never written to disk; it protects the M1 demo,
  not production. M3 replaces it (argon2id, per device, verified by the
  host, never leaving it — ADR-002).
