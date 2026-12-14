# ADR-012: Controller access — admin-minted tokens replace device passwords

Date: 2026-12-14. Status: accepted (owner decision).

## Context

Until now a view session was gated by the **device password** (ADR-005):
the agent generated one into `<state>/password.json`, printed it to the
log, and the controller had to type it into the web UI for every device,
every session. With hosts multiplying, the owner found the per-device
password both inconvenient and unnecessary: the admin plane already
holds a strong second factor (TOTP, ADR-008), and the operator is the
same single person for both planes.

The device password had one more cost: it was the only secret that
regularly crossed the network inside an envelope (opaquely relayed, but
still plaintext-at-the-endpoints on every connect).

## Decision

**View access moves to the hub perimeter, gated by the admin secret.**

1. **Token minting.** `POST /api/controller-auth` (main listener,
   per-IP budget 5/min like the admin login) exchanges one admin TOTP
   code for a controller token:
   `"expiry:nonce:hmac"`, HMAC-SHA1 over the domain-separated payload
   `controller-token:<expiry>:<nonce>` with the admin TOTP secret.
   TTL: 30 days. Domain separation ("admin-session" vs "controller-
   token") means neither value can stand in for the other: a stolen
   controller token does not open the admin plane, and an admin session
   cookie does not grant view access.

2. **Hello enforcement.** The controller hello carries the token
   (`HelloPayload.Token`). The hub rejects controller hellos without a
   valid token (`CodeBadAuth`) before any registration — a tokenless
   probe learns nothing beyond the rejection. Hosts authenticate with
   device keys (ADR-005 registration) and are unaffected.

3. **Agent demilitarized.** The agent no longer verifies any password:
   the offer that reaches it passed the hub's token gate, which is the
   same trust anchor as the admin plane. The argon2id password,
   password.json, the `-password`/`-pin` flags, and the passcred
   package are removed. Mobile hosts follow the same rule (the ADR-006
   §2 projection grant remains the consent boundary).

4. **Controller UX.** The web UI asks for the admin TOTP code once per
   browser (before the first session, or when the hub rejects an
   expired token), stores the token in localStorage, and never asks
   per-device again.

## Consequences

- **No per-device secret to type or lose.** Connecting is: pick device →
  View. One TOTP entry per browser per month.
- **The hub is the gate.** Whoever can mint a token (admin TOTP holder)
  can view every registered host; tokenless peers cannot even deliver
  an offer. This matches the single-operator model but is weaker than a
  per-device secret against a compromised *hub* — the hub itself gains
  the power to start sessions by issuing tokens. Accepted: the hub
  already terminates all signaling and could manipulate sessions anyway
  (ADR-002).
- **Back-compat.** Old agents still require a password; the new
  controller sends none, so sessions to not-yet-updated hosts fail with
  `bad-password` until the agent auto-updates (ADR-011). Old
  controllers (cached bundles) still send a password — new agents
  ignore it.
- **The offer payload keeps its (now always empty) `password` field**
  so old senders/ receivers keep parsing the envelope.
