// Signaling client for the controller side of the OpenRelay protocol v1
// (ADR-001, ADR-003): hello as controller, then offer/answer/ice relay.

export type Device = {
  id: string;
  name: string;
  platform: string;
  mode: string;
  online: boolean;
};

export type Envelope = {
  v: number;
  type: string;
  id?: string;
  from?: string;
  to?: string;
  payload?: unknown;
};

const PROTO = 1;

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
  onEnvelope: ((e: Envelope) => void) | null = null;
  onClose: (() => void) | null = null;

  connect(): Promise<void> {
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    return new Promise((resolve, reject) => {
      const ws = new WebSocket(`${proto}//${location.host}/ws`);
      this.ws = ws;
      ws.onopen = () => {
        this.send({
          v: PROTO,
          type: "hello",
          payload: {
            role: "controller",
            device_id: this.deviceID,
            name: "web",
            proto: PROTO,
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
        const e = JSON.parse(ev.data as string) as Envelope;
        if (e.type === "welcome") {
          this.registered = true;
          for (const p of this.queue) this.send(p);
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

  offer(to: string, sdp: string, password: string, transport = "") {
    this.emit({ v: PROTO, type: "offer", to, payload: { sdp, password, transport } });
  }

  /** One relay-transport envelope (ADR-010): input events, cursor, control. */
  relay(to: string, text: string) {
    this.emit({ v: PROTO, type: "relay", to, payload: { text } });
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

/** Fetch the device list from the server. */
export async function listDevices(): Promise<Device[]> {
  const res = await fetch("/api/devices");
  if (!res.ok) throw new Error(`HTTP ${res.status}`);
  return (await res.json()) as Device[];
}
