// Side-channel tunnel over the hub relay (ADR-010 amendment 3): files,
// terminal and audio protocols ride the same signaling WebSocket as the
// relay media instead of dedicated DataChannels. VirtualChan mimics the
// RTCDataChannel surface files.ts/term.ts/audio.ts already use, so the
// panel code is transport-agnostic: control JSON goes out as chan-tagged
// relay envelopes, bulk bytes as chan-flagged binary relay frames
// (flags=1, payload [tag][bytes]) — identical shapes to the agent's.
import type { Signal } from "./signal";

/** The DataChannel surface the side panels rely on. Handler slots use
 * the loose DOM-compatible shapes: an RTCDataChannel must stay assignable
 * to Chan so the p2p code path needs no casts. */
export type Chan = {
  binaryType: string;
  readyState: string;
  bufferedAmount: number;
  send(data: string | Uint8Array | ArrayBuffer): void;
  close(): void;
  onopen: ((...args: any[]) => any) | null;
  onclose: ((...args: any[]) => any) | null;
  onmessage: ((ev: MessageEvent) => any) | null;
};

/** Channel tags — must match signaling.ChanFiles/Term/Audio on the agent. */
export const TAG_FILES = "f";
export const TAG_TERM = "t";
export const TAG_AUDIO = "a";

/** Tags whose agent-side handler starts on an explicit open marker:
 * the terminal spawns its shell and audio opens its capture on
 * chan-open (the p2p DataChannel open event has no tunnel equivalent).
 * files is request/response and needs no marker. */
const ANNOUNCE = new Set([TAG_TERM, TAG_AUDIO]);

/** One virtual channel bound to a tag on the relay tunnel. */
export class VirtualChan implements Chan {
  binaryType = "arraybuffer";
  readyState = "connecting";
  onopen: ((...args: any[]) => any) | null = null;
  onclose: ((...args: any[]) => any) | null = null;
  onmessage: ((ev: MessageEvent) => any) | null = null;

  constructor(private hub: ChanHub, readonly tag: string) {}

  get bufferedAmount(): number {
    // The tunnel queues in the WebSocket itself; its bufferedAmount is
    // the honest backpressure signal for the upload pump.
    return this.hub.wsBuffered();
  }

  /** The relay session was confirmed: the tunnel is usable. */
  open() {
    if (this.readyState !== "connecting") return;
    this.readyState = "open";
    this.onopen?.();
  }

  /** Session gone: mark closed and surface it (panel shows disconnected). */
  shut() {
    if (this.readyState === "closed") return;
    this.readyState = "closed";
    this.onclose?.();
  }

  send(data: string | Uint8Array | ArrayBuffer): void {
    if (this.readyState !== "open") return;
    if (typeof data === "string") {
      this.hub.sendText(this.tag, data);
    } else {
      this.hub.sendBinary(this.tag, data);
    }
  }

  close(): void {
    // Tell the agent to stop the handler (kill the shell / stop the
    // capture) before dropping the channel locally. Teardown paths use
    // shut() instead — the whole session is dying there anyway.
    if (ANNOUNCE.has(this.tag) && this.readyState === "open") {
      this.hub.sendText(this.tag, JSON.stringify({ kind: "chan-close" }));
    }
    this.hub.remove(this.tag);
    this.shut();
  }

  /** Deliver one inbound message (ChanHub dispatch). */
  deliver(data: string | ArrayBuffer) {
    if (this.readyState !== "open") return;
    this.onmessage?.(new MessageEvent("message", { data }));
  }
}

/** Per-session tunnel: owns the virtual channels and the demuxer. */
export class ChanHub {
  private chans = new Map<string, VirtualChan>();

  constructor(
    private sig: Signal,
    private peer: () => string,
    private alive: () => boolean,
  ) {}

  /** Create (or return the existing) virtual channel for a tag. */
  make(tag: string): VirtualChan {
    let v = this.chans.get(tag);
    if (!v) {
      v = new VirtualChan(this, tag);
      this.chans.set(tag, v);
      if (this.alive()) this.activate(v);
    }
    return v;
  }

  /** The relay answer arrived: open every channel created so far. */
  ready() {
    for (const v of this.chans.values()) {
      if (v.readyState === "connecting") this.activate(v);
    }
  }

  /** Open a virtual channel and announce it to the agent if the tag's
   * handler needs the explicit marker. */
  private activate(v: VirtualChan) {
    v.open();
    if (ANNOUNCE.has(v.tag)) {
      this.sendText(v.tag, JSON.stringify({ kind: "chan-open" }));
    }
  }

  /** Binary relay frame with flags=1: payload is [tag][bytes]. */
  dispatchBinary(tag: string, data: Uint8Array) {
    const v = this.chans.get(tag);
    if (!v) return;
    v.deliver(data.slice().buffer);
  }

  /** Chan-tagged relay envelope (text control from the agent). */
  dispatchText(tag: string, text: string) {
    this.chans.get(tag)?.deliver(text);
  }

  /** v1 bridge: the agent's binary chan frame wrapped in base64. */
  dispatchB64(tag: string, b64: string) {
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    this.chans.get(tag)?.deliver(out.buffer);
  }

  /** Session teardown: close everything (panels show disconnected). */
  closeAll() {
    for (const v of this.chans.values()) v.shut();
    this.chans.clear();
  }

  remove(tag: string) {
    this.chans.delete(tag);
  }

  sendText(tag: string, text: string) {
    this.sig.relayChan(this.peer(), tag, text);
  }

  sendBinary(tag: string, data: Uint8Array | ArrayBuffer) {
    this.sig.binaryChan(this.peer(), tag, data);
  }

  wsBuffered(): number {
    return this.sig.buffered();
  }
}
