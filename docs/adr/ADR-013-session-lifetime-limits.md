# ADR-013: Session lifetime limits

Date: 2026-12-14
Status: accepted

## Context

A view session lives until a participant ends it: the controller presses
Disconnect, the host agent stops, the signaling socket dies, or the
relay transport reports the peer gone. Nothing caps how long a session
can run. For a single-owner fleet that is usually fine, but a forgotten
streaming session keeps the camera rolling: capture, encode, and relay
bandwidth run indefinitely, and an abandoned managed session keeps the
machine remotely controllable until the browser tab closes.

Owners who share the hub with family machines (assisted hosts) or leave
views open on a wall panel asked for an optional stopcock.

## Decision

1. Two host-side, opt-in session limits on the agent (ADR-013):
   `-max-session-min N` hard-ends every session after N minutes;
   `-idle-min N` ends a session after N minutes **without deliberate
   controller activity**. Both default to 0 (off) — the historical
   behavior and the mobile host default.
2. Deliberate activity = parsed input events, §5 actions, clipboard
   operations. Stream keepalives (keyframe requests, perf envelopes,
   tile announcements) do **not** count: a passive viewer is idle by
   definition — watching without controlling earns nothing.
3. The manager checks deadlines on a coarse ticker (15 s; the check
   compares wall-clock deadlines, so the tick only bounds detection
   latency). On breach the controller first receives one `session-ended`
   ctrl event (`reason: max-duration` / `idle`), then the session is
   torn down through the normal close path (capture stops, the session
   audit report is written as with any other end).
4. The web controller handles `session-ended` by stopping cleanly and
   returning to the device list; the note carries the reason.

## Consequences

- Default deployments change nothing; the limits exist for owners who
  want them (relatives' machines, always-on panels).
- A passive viewer CAN be disconnected mid-watch by `-idle-min` — that
  is the documented contract: idle counts controller-to-host activity,
  not attention. Operators who want watch-only streams should use only
  `-max-session-min`.
- Input-denied events (assisted host without `-allow-input`) still
  reset the idle clock: the controller is at the keyboard either way.
- The limits live on the HOST, not the hub — the hub never sees the
  flags. A hub-side kick remains the admin active-sessions panel idea
  (roadmap, M).
