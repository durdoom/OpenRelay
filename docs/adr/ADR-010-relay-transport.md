# ADR-010: Relay transport through the hub

Date: 2026-12-12
Status: Accepted

## Context

M1 media (ADR-003) is peer-to-peer WebRTC over host candidates: both
peers are expected to sit on the same LAN and speak UDP directly. That
covers the primary self-hosted story, but not real topologies users
actually have: a laptop carried off-site and brought back through a
VPN tunnel (WireGuard/Keenetic hands out a 172.16.x.x address while
the controller stays on 192.168.1.x), NAT-segmented networks, or
routers that isolate the tunnel from the home segment by default. In
those setups ICE finds no working candidate pair — there is no STUN
(no public IP to reflex) and no TURN (M1 has none) — and the view
shows "connection lost" although signaling works fine for both sides.

The hub is the trust anchor of the whole design (ADR-002): it
authenticates hosts (ADR-005), authorizes controllers, and already
carries every signaling envelope for the session. Both peers also keep
a live WebSocket to it — the same path that survives the VPN.

RustDesk ships the same shape: direct P2P when it works, relay through
their infrastructure when it does not.

## Decision

The controller retries a failed session as a **relay session**: it
sends a second offer with `transport: "relay"` (after a 3.5 s ICE
window for p2p). A relay session carries no WebRTC at all:

- The host answers `{sdp: "", transport: "relay"}` after the same
  password check, then streams the existing ADR-003 chunk format
  (`[u32 seq][u8 flags][u16 idx][u16 count][u16 len]` + JPEG bytes) as
  `relay` envelopes — one base64 chunk per envelope — through its
  signaling connection. Cursor updates and action results ride the
  same envelope type as text.
- The controller sends input events as relay text envelopes,
  byte-identical to or1 text frames; the host feeds them into the same
  `handleInput` path (password gating, input consent, audit counters —
  nothing is bypassed).
- The hub forwards `relay` envelopes verbatim between the two
  registered sessions, like offer/answer/ice already do (ADR-001).
- Session teardown is the existing `bye` → `Drop` path; a dead
  WebSocket fails the host's envelope writes and ends the capture
  loop. A controller that vanishes WITHOUT a close (tab killed, network
  drop) is different: its envelopes still reach the hub, which bounces
  each one back as a `peer-offline` error mirroring the intended `To`.
  The host ends the relay session on the first such error for its
  controller's id — the only liveness signal a relay session has (p2p
  gets ICE state changes instead); stale errors for older peer ids are
  ignored so a replaced session cannot kill its successor.

The browser keeps its reassembler and canvas path unchanged: relay
data envelopes are decoded from base64 and fed to the same chunk
parser; p2p and relay sessions share the whole downstream pipeline.

## Consequences

- OpenRelay works in any topology where both endpoints can reach the
  hub — the VPN case that motivated this ADR needs **zero** router or
  firewall changes.
- Extra latency and hub bandwidth: relayed traffic is TCP (WS) with
  ~33% base64 overhead and one extra hop. On the LAN/VPN that is
  acceptable; p2p remains the default and the relay is only the
  fallback. The adaptive encoder (downscale, static-frame skip,
  congestion-stepped JPEG quality) keeps relayed sessions lean.
- Files, terminal and audio stay p2p-only for now: they own dedicated
  DataChannels with their own protocols (ADR-009). Relaying them means
  framing those protocols over envelopes too — deferred until needed;
  the view + input path is what makes a remote machine usable.
- Envelope size cap (1 MiB, ADR-001) comfortably fits a 16 KiB chunk;
  the cap also bounds any future relayed file-transfer framing.
- TURN is deliberately not implemented: it would need a new UDP
  listener, firewall rules on the hub host, credential plumbing into
  both peers and browsers, and it relays through the same hub anyway.
  The WS relay achieves the same fallback with the transport we
  already trust and run.

## Amendment (2026-12-14): binary relay framing, protocol 2

The base64 JSON envelopes carried every video chunk — +33% wire bytes
plus JSON encode/decode at the hub and both peers on the hottest path.
Protocol 2 replaces them for media with raw binary WS frames:

    [u8 frame version = 1][u8 flags = 0][16-byte peer device id][payload]

- Negotiation: the hello `proto` field accepts 1..2 (`ProtoVersion` is
  now 2). The welcome echoes the negotiated version; a sender uses
  binary frames iff its connection negotiated 2. Senders never learn
  the receiver's version — the hub bridges: to a v2 receiver it
  forwards the frame with the header rewritten to the sender's id; to
  a v1 receiver it wraps the payload in the classic base64 relay
  envelope. Old agents and old browsers keep working unchanged.
- Direction: media flows agent → controller only (input/cursor/actions
  stay small JSON relay envelopes). A v1 sender cannot inject binary
  frames (the hub rejects them with an error envelope); inbound binary
  frames at an agent are dropped, never fatal.
- The 1 MiB read cap (ADR-001) applies to binary frames too.

## Amendment (2026-12-14): side-channel tunnel — files over relay

The M4a file transfer (ADR-009) stayed p2p-only in the base decision;
a relay (VPN) session had no files panel. The tunnel generalizes: the
side-channel protocols ride the same signaling path as the relay
media, multiplexed, with the hub staying a dumb pipe.

- Control JSON (file list / offer / accept / progress / complete) goes
  in a relay envelope whose payload carries a channel tag:
  `RelayPayload{Ch: "f", Text: <protocol JSON>}`. The agent's
  `HandleRelay` routes `Ch != ""` to the channel handler instead of the
  input path.
- Bulk bytes (16 KiB chunks) go as binary relay frames with
  **flags = 1** (media keeps flags = 0) and payload `[u8 tag][bytes]`.
  `EncodeChanRelay` builds them; the hub forwards the payload verbatim
  and rewrites only the header — the flags byte must ride along
  unchanged (it is what receivers demultiplex on; a regression here
  makes tunnel frames indistinguishable from media). A v1 receiver
  gets the classic base64 bridge, which preserves `[tag][bytes]`
  inside `Data`.
- The agent parses inbound binary frames instead of dropping them:
  flags = 1 routes the payload to `HandleRelayBinary` (media itself is
  still agent → controller only; flags = 0 inbound stays dropped).
- The controller binds the side panels to VirtualChan objects
  (`chan.ts`) that mimic the RTCDataChannel surface — send/onmessage/
  readyState/bufferedAmount (the socket queue is the honest
  backpressure) — so `files.ts`, `term.ts`, `audio.ts` are
  transport-agnostic. A relay answer rebinds the panels onto the
  tunnel; the p2p DataChannels never open there anyway.
- Terminal (`t`) and audio (`a`) use the same shapes and are wired:
  the tunnel has no channel-creation moment, so their handlers start on
  an explicit `chan-open` control (the web sends it when the panel
  creates the virtual channel) and stop on `chan-close` (the web sends
  it when the user closes the panel). A natural shell exit ships a
  `term-closed` notice instead of closing the DataChannel; an
  audio-less host answers chan-open with an `audio-denied` notice.
  Consent gates move from channel creation into the start paths (the
  gates are fixed per session, so the timing is equivalent).
- Liveness/teardown: the tunnel lives and dies with the relay session
  (Drop tears the side handlers down); there is no per-channel close
  frame. A mixed-version peer never sends tunnel requests, so old
  bundles see no tunnel traffic at all.
- Verified end to end: files on the forced-relay rig (stream + list +
  download digest-checked + upload byte-identical); terminal live (a
  real shell echoed a marker command through the tunnel, resize
  included); audio round-trip at the manager level with a stub source
  plus the live chan-open→denial round trip (the rig's Windows audio
  stack is broken machine-wide, so live frames need a healthy host).
  Unit coverage: TestRelayFilesTunnelUploadAndDownload,
  TestRelayTermTunnel, TestRelayTermDenied, TestRelayAudioTunnel,
  TestRelayAudioUnsupported, TestHubChanRelayFlagsSurvive.

