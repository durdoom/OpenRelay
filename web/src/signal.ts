// Signaling client for the controller side of the OpenRelay protocol v1
// (ADR-001, ADR-003): hello as controller, then offer/answer/ice relay.

export type Device = {
  id: string;
  name: string;
  platform: string;
  mode: string;
  online: boolean;
  /** Live login sessions on the host (session targeting): the session
   * picker offers streaming one of these instead of the console. */
  logins?: LoginSession[];
};

/** One login session on a host (Windows WTS enumeration). */
export type LoginSession = {
  id: string;
  user?: string;
  state?: string;
  name?: string;
};

/** One host display (multi-monitor): enumeration index plus
 * desktop-coordinate bounds; the stream frames carry the aspect. */
export type DisplayInfo = {
  i: number;
  x?: number;
  y?: number;
  w: number;
  h: number;
  primary?: boolean;
};

export type Envelope = {
  v: number;
  type: string;
  id?: string;
  from?: string;
  to?: string;
  payload?: unknown;
};

const PROTO = 2;

// Controller access token (ADR-012): minted by POST /api/controller-auth
// (one admin TOTP code), kept per browser, sent in every hello. The hub
// rejects tokenless controller hellos.
const TOKEN_KEY = "or_ctrl_token";

export function storedToken(): string {
  return localStorage.getItem(TOKEN_KEY) ?? "";
}

/** Auth header for the gated controller API (device list, stats). */
export function authHeaders(): Record<string, string> {
  const tok = storedToken();
  return tok ? { authorization: `Bearer ${tok}` } : {};
}

export function saveToken(tok: string) {
  localStorage.setItem(TOKEN_KEY, tok);
}

export function clearToken() {
  localStorage.removeItem(TOKEN_KEY);
}

/** Exchange one admin TOTP code for a controller token (30 days). */
export async function controllerAuth(code: string): Promise<string> {
  const res = await fetch("/api/controller-auth", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ code }),
  });
  const body = (await res.json().catch(() => ({}))) as { token?: string; error?: string };
  if (!res.ok) throw new Error(body.error ?? `HTTP ${res.status}`);
  if (!body.token) throw new Error("no token in response");
  saveToken(body.token);
  return body.token;
}

/**
 * Silent token mint (ADR-015): this browser already holds a valid admin
 * session cookie, so no second TOTP entry is needed — the admin plane
 * mints the view token directly. Resolves "" when there is no admin
 * session (the caller falls back to the code form).
 */
export async function controllerAuthViaAdmin(): Promise<string> {
  try {
    const res = await fetch("/admin/api/controller-token", { credentials: "same-origin" });
    if (!res.ok) return "";
    const body = (await res.json().catch(() => ({}))) as { token?: string };
    if (!body.token) return "";
    saveToken(body.token);
    return body.token;
  } catch {
    return "";
  }
}

function randomDeviceID(): string {
  const b = new Uint8Array(16);
  crypto.getRandomValues(b);
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

/** One signaling connection to the server. */
export class Signal {
  private ws: WebSocket | null = null;
  private queue: Envelope[] = [];
  private registered = false;
  readonly deviceID = randomDeviceID();
  /** Protocol the hub negotiated for this connection (welcome echo):
   * >= 2 means relay media arrives as raw binary frames (18-byte header:
   * version, flags, sender device id) instead of base64 JSON envelopes. */
  relayBinary = false;
  onEnvelope: ((e: Envelope) => void) | null = null;
  /** Binary relay media chunk: raw frame bytes (already header-stripped). */
  onBinaryRelay: ((data: Uint8Array) => void) | null = null;
  /** Chan-tunnel frame (flags=1, ADR-010 amendment 3): tag byte plus the
   * payload — files/term/audio bytes through the same WebSocket. */
  onChanRelay: ((tag: string, data: Uint8Array) => void) | null = null;
  onClose: (() => void) | null = null;

  connect(): Promise<void> {
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    return new Promise((resolve, reject) => {
      const ws = new WebSocket(`${proto}//${location.host}/ws`);
      this.ws = ws;
      ws.binaryType = "arraybuffer";
      ws.onopen = () => {
        this.send({
          v: PROTO,
          type: "hello",
          payload: {
            role: "controller",
            device_id: this.deviceID,
            name: "web",
            proto: PROTO,
            token: storedToken(),
          },
        });
        resolve();
      };
      ws.onerror = () => reject(new Error("websocket failed"));
      ws.onclose = () => {
        this.registered = false;
        this.onClose?.();
      };
      ws.onmessage = (ev) => {
        if (ev.data instanceof ArrayBuffer) {
          // Binary relay frame: [u8 version][u8 flags][16-byte sender id]
          // [payload]. flags=0 is media (ADR-010 protocol 2), flags=1 is
          // the side-channel tunnel (amendment 3): payload [tag][bytes].
          const frame = new Uint8Array(ev.data);
          if (frame.length < 18 || frame[0] !== 1) return; // unknown frame: drop
          if (frame[1] === 1) {
            this.onChanRelay?.(String.fromCharCode(frame[18]), frame.slice(19));
            return;
          }
          this.onBinaryRelay?.(frame.slice(18));
          return;
        }
        const e = JSON.parse(ev.data as string) as Envelope;
        if (e.type === "welcome") {
          this.registered = true;
          const p = e.payload as { proto?: number } | undefined;
          this.relayBinary = (p?.proto ?? 1) >= 2;
          for (const q of this.queue) this.send(q);
          this.queue = [];
          return;
        }
        this.onEnvelope?.(e);
      };
    });
  }

  private send(e: Envelope) {
    this.ws?.send(JSON.stringify(e));
  }

  /** Send an envelope, queuing until the welcome completes registration. */
  private emit(e: Envelope) {
    if (this.registered) {
      this.send(e);
    } else {
      this.queue.push(e);
    }
  }

  /** display selects the host display to capture (multi-monitor;
   * 0 / undefined = first display, the historical default). session
   * targets a foreign login session (session targeting); undefined or
   * "console" keeps the default console view. */
  offer(to: string, sdp: string, transport = "", display = 0, session = "") {
    this.emit({
      v: PROTO,
      type: "offer",
      to,
      payload: {
        sdp,
        transport,
        display: display || undefined,
        session: session || undefined,
      },
    });
  }

  /** One relay-transport envelope (ADR-010): input events, cursor, control. */
  relay(to: string, text: string) {
    this.emit({ v: PROTO, type: "relay", to, payload: { text } });
  }

  /** Chan-tagged relay envelope (amendment 3): side-channel control JSON. */
  relayChan(to: string, tag: string, text: string) {
    this.emit({ v: PROTO, type: "relay", to, payload: { ch: tag, text } });
  }

  /** Chan-flagged binary relay frame (amendment 3): side-channel bulk
   * bytes — [version][flags=1][peer id][tag][data]. Only valid once the
   * hub negotiated protocol 2 (channels open after the relay answer). */
  binaryChan(to: string, tag: string, data: Uint8Array | ArrayBuffer) {
    const payload = data instanceof Uint8Array ? data : new Uint8Array(data);
    const frame = new Uint8Array(19 + payload.length);
    frame[0] = 1;
    frame[1] = 1;
    for (let i = 0; i < 16; i++) {
      frame[2 + i] = parseInt(to.slice(i * 2, i * 2 + 2), 16);
    }
    frame[18] = tag.charCodeAt(0);
    frame.set(payload, 19);
    this.ws?.send(frame);
  }

  /** Bytes queued on the signaling socket: the tunnel's backpressure
   * signal (the virtual channels' bufferedAmount). */
  buffered(): number {
    return this.ws?.bufferedAmount ?? 0;
  }

  ice(to: string, candidate: string) {
    this.emit({ v: PROTO, type: "ice", to, payload: { candidate } });
  }

  bye(to: string) {
    this.emit({ v: PROTO, type: "bye", to });
  }

  close() {
    this.ws?.close();
    this.ws = null;
    this.registered = false;
    this.queue = [];
  }
}

/** Fetch the device list from the server (gated, ADR-015). */
export async function listDevices(): Promise<Device[]> {
  const res = await fetch("/api/devices", { headers: authHeaders() });
  if (!res.ok) throw new Error(`HTTP ${res.status}`);
  return (await res.json()) as Device[];
}
