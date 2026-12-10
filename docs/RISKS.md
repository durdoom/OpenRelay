# Known risks and gaps

Updated every milestone. "Accepted" means consciously shipped in that
milestone with a scheduled fix.

## M1

- **Unauthenticated signaling.** Any client can claim any device id and
  receive signaling for it; view sessions are gated only by the pairing PIN.
  Accepted for M1; closed in M3 (device keypairs + argon2id passwords). The
  PIN lives in the agent log and in memory only. **Never expose an M1 server
  to the internet.**
- **Plaintext dev default.** The server speaks plain HTTP/WS. TLS + Let's
  Encrypt autocert slipped from M1 to M3 (M1 was scoped LAN-only to keep the
  media path small). The media path itself is DTLS-encrypted end to end.
- **Pairing PIN ≠ authentication.** It gates the view session only; it does
  not identify the controller. Treat it as a screen-guard, not a login.
- **PIN visibility.** The PIN is printed to the agent log; anyone who can
  read the host's log can watch the screen. Mitigation: `-pin` flag and a
  secure display path (admin UI) are planned for M3.
- **JPEG bandwidth.** ~25–60 Mbps at 1080p/15fps/q70 — LAN-only by design;
  a real video codec (hardware H264) is the M2+ answer, with an explicit
  CGO decision to be made then (ADR to follow).
- **Capture CPU.** Full-frame GDI capture + JPEG costs ~30–50% of one core
  at defaults. `-fps`/`-jpeg-quality` are the M1 knobs; dirty-region capture
  is the later optimization.

## M0

- **Agent identity on disk.** The Ed25519 seed is stored as JSON
  (`agent-state/agent.json`, mode 0600). Windows enforces the mode only
  weakly; TPM-backed storage is planned for M3.
- **No message queuing.** Signaling is ephemeral: if a peer is offline,
  messages fail with `peer-offline` instead of being queued. By design.
- **SQLite backup window.** Single-file WAL database; copy the `.db` (+
  `-wal`, `-shm`) while the server is stopped, or use the SQLite backup API
  (planned for the admin UI backup command).

### Resolved

- ~~Windows CGO helper for capture~~ — M1 chose pure-Go GDI capture instead
  (ADR-003); no CGO anywhere, single static binary preserved.
