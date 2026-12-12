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
