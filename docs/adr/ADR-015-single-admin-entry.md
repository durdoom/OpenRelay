# ADR-015: single admin entry — the admin console IS the front door

Date: 2026-12-14
Status: accepted

## Context

The owner's expected flow (ScreenConnect-style): open the hub address,
log in once, land in the admin console, press View — and be IN the
session. The pieces existed but asked for two TOTP entries: the admin
plane at /admin/ gated its console, and the controller app gated view
sessions with its own code form (both fed by the same admin secret).
The View button in the admin device table opened the controller app's
device list, which then demanded the code again — for a browser that
had already proven possession of the secret seconds earlier.

## Decision

1. The admin plane gains `GET /admin/api/controller-token` (behind the
   session cookie): it mints the same 30-day controller token the TOTP
   exchange produces — same secret, same HMAC verification at hello.
2. The controller app, when it has no token, first tries the silent
   mint (`controllerAuthViaAdmin`); only when the browser has no admin
   session does the TOTP code form appear. Direct controller access
   without an admin login keeps working exactly as in ADR-012.
3. The admin device table's View button deep-links to
   `/?device=<id>`; the controller app honors the parameter by starting
   that session as soon as the device list loads (with a bounded retry
   while the poll completes).

## Consequences

- One login per browser gates everything: admin console, view tokens,
  deploys. The TOTP code form remains the entry for browsers without
  an admin session (and for re-auth after the cookie expires).
- The cookie path stays scoped to /admin — the silent mint rides the
  existing session cookie and no new cookie is introduced; the token
  itself still lives in the controller app's localStorage with its
  30-day TTL (rotation of the admin secret invalidates both).
- Deep links carry device IDs (opaque), never names; a stale link
  surfaces a clear "device from the link not found" error instead of
  silently connecting to the wrong machine.
- Nothing is visible to anonymous visitors (owner requirement): the
  public controller API (`/api/devices`, `/stats`) answers 401 unless
  the request carries a valid view token or admin cookie
  (`admin.Server.Authorize`, fail closed), and the controller app,
  finding neither a token nor a mintable admin session, redirects
  bare `/` to the admin login. The STRIDE-lite pass lives in
  docs/SECURITY.md.
