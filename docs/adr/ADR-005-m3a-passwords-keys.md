# ADR-005: M3a — device passwords and key-authenticated registration

Date: 2026-12-10 (M3a)
Status: partially superseded — the device **password** half was removed
by ADR-012 (controller access via admin-minted tokens, owner decision
2026-12-14); the **key-authenticated registration** half stands.

## Context

After M2 the threat model has two holes:

1. **Device-id spoofing.** Any WebSocket client could say `hello` with a
   known device id and take over its registry entry (the server replaced
   the real host's session on reconnect, ADR-001 rule 2 — which cuts off
   the owner and answers *future* offers as the attacker).
2. **The pairing PIN is weak auth.** Six digits guarded both viewing and
   (since M2) typing into the host. An offline-guessable secret with a
   fast server-side comparison is below the bar for an input-capable
   remote desktop.

M3 closes both. This ADR covers the first M3 increment (M3a); TLS
autocert + rate limiting and the TOTP admin plane follow as M3b/M3c with
their own ADRs.

## Decision

### 1. Device passwords (argon2id) replace the PIN

- The agent keeps a **device password** for view sessions in
  `<state>/password.json` (0600): `{"password", "hash", "created_at"}`.
  The plaintext is stored **on the host only** — same threat model as
  `agent.json`, which already holds the Ed25519 seed. Keeping the
  plaintext lets the operator recover the password on restart (a hash is
  not reversible); the hash is the working copy used for verification.
- The hash is **argon2id** in PHC form
  (`$argon2id$v=19$m=19456,t=2,p=1$…`), 16-byte random salt, 32-byte
  key — OWASP-recommended interactive parameters. Verification is
  constant-time over the derived keys.
- The offer payload carries `password` (was `pin`). The **host** verifies
  it before answering; the plaintext password transits the relay opaquely
  and is never persisted server-side, logged, or echoed.
- Flags: `-password X` (persists into password.json so restarts keep it;
  mutually exclusive with `-pin`), `-pin` kept as a **deprecated alias**
  with a startup warning, no flag = load-or-generate a 12-char
  unambiguous password (~70 bits) shown once in the log and stored.
- Denial reason is now `bad-password` (was `bad-pin`).
- Passwords are **exact strings**: no whitespace/case normalization
  (argon2 verification is byte-exact).

### 2. Devices prove their id with their key (TOFU + challenge)

The M0 rule "device id = hex(sha256(pubkey)[:16])" becomes enforced, not
just derived:

- **Hello binding (always).** A host hello must carry `pubkey` (base64,
  raw 32-byte Ed25519 public key). Validation rejects any hello whose id
  is not `sha256(pub)[:16]` — a client cannot claim an id it does not
  hold the key for, even on first contact. Controllers must not send
  `pubkey` (they authenticate per-device with the password at offer
  time).
- **Server-side registry.** The SQLite `devices` row now records the
  public key (`public_key BLOB`, present since the M0 schema).
- **First use = TOFU.** Unknown id (or a pre-M3 row with no key): the
  server stores the hello's key and proceeds without a challenge. The
  id/key binding check means this only ever registers a self-consistent
  identity; the operator audits new devices from the log line
  `device key registered (first use)`.
- **Known key = proof of possession.** The welcome carries a 32-byte
  random `challenge` (hex). The host answers with an `auth` envelope:
  `{nonce: <challenge>, sig: <Ed25519 over "openrelay/auth\0" + deviceID
  + ":" + challenge>}`. The domain-separation prefix and the id inside
  the signed message make cross-protocol or cross-device replay
  impossible; the fresh per-connection nonce makes recorded auths
  unusable. The server must receive a valid `auth` within `AuthTimeout`
  (10s) or drops the connection.
- **Key mismatch = reject.** A hello presenting a different key for a
  registered id gets `bad-auth` and a WARN audit line; the real owner is
  never displaced.
- With no backing store (unit tests) the auth path is skipped entirely.

### 3. What does NOT change

- The relay remains opaque: passwords and signatures flow through the
  same envelopes as offers/answers; the server only verifies device
  *registration*, not session contents.
- WebRTC/DataChannel media security is unchanged (ADR-003).
- Input-control consent rules are unchanged (ADR-004).

## Consequences

- **Spoofing a registered device is now infeasible** without the private
  seed (0600 file on the host; TPM migration noted in M5).
- **PIN-guessing becomes password-cracking** against argon2id at ~100 ms
  per guess from the log only — the secret never leaves the host, and a
  12-char generated password is outside brute-force reach; operator-set
  passwords are their responsibility (README says so).
- **TOFU residual risk (accepted):** an attacker who registers a victim
  id *before* the real device ever connects owns that binding. This is
  the classic TOFU trade-off; mitigations (admin-plane key reset, one
  time-token first pairing) land with M3c. For LAN-single-owner use it
  is acceptable.
- `-pin` keeps working one release so existing scripts do not break; it
  now feeds the same argon2id pipeline.
- The stored plaintext password is the deliberate usability trade-off
  discussed above; disk attackers already own the seed and the session
  itself.
- Later M3 increments: M3b TLS + rate limits; M3c admin plane + TOTP +
  audit log + device management (including key reset).

## Verification

- `passcred`: hash/verify round-trip, fresh salts, tamper rejection,
  PHC parse negatives, generated-password shape and uniqueness.
- `identity`: sign/verify over the exact auth message, key binding.
- `signaling` hub: TOFU registers the key (no challenge), known key gets
  a 64-hex challenge and accepts a valid signature, wrong-key signature
  rejected (`bad-auth`, no registration), key-mismatch hello rejected
  pre-welcome, controller-with-pubkey rejected (`bad-payload`).
- `session`: exact-password accept, wrong-password `bad-password` denial,
  empty-hash manager denies everything (unchanged M1 semantics).
- Live smoke (this repo, Windows host): fresh agent state → password
  generated and logged, key registered (first use); agent restart →
  challenge + `device authenticated`; Go controller with correct password
  streams frames; wrong password → `session-denied/bad-password`.
