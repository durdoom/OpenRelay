# Known risks and gaps

Updated every milestone. "Accepted" means consciously shipped in that
milestone with a scheduled fix.

## M0

- **Unauthenticated signaling.** Any client can claim any device id and
  receive signaling for it. Accepted for M0; closed in M3 (device keypairs +
  server registry). **Never expose an M0 server to the internet.**
- **Plaintext dev default.** The server currently speaks plain HTTP/WS
  (default `:8080`). TLS + Let's Encrypt autocert land in M1.
- **Agent identity on disk.** The Ed25519 seed is stored as JSON
  (`agent-state/agent.json`, mode 0600). Windows enforces the mode only
  weakly; TPM-backed storage is planned for M3.
- **No message queuing.** Signaling is ephemeral: if a peer is offline,
  messages fail with `peer-offline` instead of being queued. By design.
- **SQLite backup window.** Single-file WAL database; copy the `.db` (+
  `-wal`, `-shm`) while the server is stopped, or use the SQLite backup API
  (planned for the admin UI backup command).
- **Windows CGO helper (upcoming M1).** DXGI Desktop Duplication will require
  a CGO helper process — extra signing/distribution overhead tracked here
  before implementation starts.
