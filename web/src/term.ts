// Terminal panel over the or-term DataChannel (ADR-009 M4b). The host
// answers binary frames with PTY bytes; text frames are the resize
// request outbound and the term-denied notice inbound. The channel may
// be a relay-tunnel VirtualChan (ADR-010 amendment 3).
import type { Chan } from "./chan";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";

export type TermState = {
  open: boolean; // panel visible / channel created
  denied: string | null; // term-denied reason from the host
  dead: boolean; // channel closed (shell exited or host gone)
};

export function initialTermState(): TermState {
  return { open: false, denied: null, dead: false };
}

export class TermSession {
  private dc: Chan | null = null;
  private term: Terminal | null = null;
  private fit: FitAddon | null = null;
  private resizeObs: ResizeObserver | null = null;
  private enc = new TextEncoder();
  private pending: Uint8Array<ArrayBuffer>[] = []; // keystrokes typed before the channel opens
  onState: ((s: TermState) => void) | null = null;

  /** Create the channel, mount xterm into host and wire the plumbing. */
  open(host: HTMLElement) {
    if (this.dc) return; // already open
    this.term = new Terminal({
      fontFamily: "Consolas, 'Courier New', monospace",
      fontSize: 13,
      cursorBlink: true,
      convertEol: false,
      scrollback: 5000,
      theme: { background: "#101418" },
    });
    this.fit = new FitAddon();
    this.term.loadAddon(this.fit);
    this.term.open(host);
    try {
      this.fit.fit();
    } catch {
      /* zero-size host before layout; the observer retries */
    }

    const dc = this.pcChannel();
    if (!dc) {
      this.term.write("\x1b[31mno peer connection\x1b[0m\r\n");
      return;
    }
    this.dc = dc;

    // Keyboard → PTY stdin as binary frames; buffer until open because
    // the operator may start typing while ICE is still negotiating.
    this.term.onData((data) => {
      if (this.dc && this.dc.readyState === "open") {
        this.dc.send(this.enc.encode(data));
      } else {
        this.pending.push(this.enc.encode(data));
      }
    });
    const flush = () => {
      for (const b of this.pending) this.dc?.send(b);
      this.pending = [];
      this.sendResize();
    };
    if (dc.readyState === "open") {
      flush();
    } else {
      dc.onopen = () => {
        flush();
      };
    }

    // Host → terminal: binary PTY output, text = control notices.
    dc.onmessage = (ev) => {
      if (typeof ev.data === "string") {
        this.onControl(ev.data);
        return;
      }
      if (ev.data instanceof ArrayBuffer) {
        this.term?.write(new Uint8Array(ev.data));
      }
    };
    dc.onclose = () => {
      this.term?.write("\r\n\x1b[33m[terminal channel closed]\x1b[0m\r\n");
      this.emit({ open: true, denied: null, dead: true });
    };

    // Fit on layout changes and report the dimensions to the host PTY.
    this.resizeObs = new ResizeObserver(() => this.sendResize());
    this.resizeObs.observe(host);
    this.sendResize();
    this.term.focus();
    this.emit({ open: true, denied: null, dead: false });
  }

  private pcChannel(): Chan | null {
    // The session object hands us the factory via openOn; without it we
    // cannot create a channel.
    return this.factory?.() ?? null;
  }

  /** Channel factory injected by App (pc.createDataChannel or the relay
   * tunnel bound). */
  factory: (() => Chan | null) | null = null;

  private onControl(text: string) {
    try {
      const p = JSON.parse(text) as { kind?: string; reason?: string };
      if (p.kind === "term-denied") {
        this.term?.write(`\x1b[31mhost denied the terminal: ${p.reason ?? "unknown"}\x1b[0m\r\n`);
        this.emit({ open: true, denied: p.reason ?? "unknown", dead: true });
      }
      if (p.kind === "term-closed") {
        // Tunnel mode: the shell exited on its own (p2p would have
        // closed the DataChannel instead).
        this.term?.write("\r\n\x1b[33m[shell exited]\x1b[0m\r\n");
        this.emit({ open: true, denied: null, dead: true });
      }
    } catch {
      /* ignore junk text frames */
    }
  }

  /** Report xterm dimensions to the host PTY. */
  private sendResize() {
    if (!this.fit || !this.dc || this.dc.readyState !== "open") return;
    const dims = this.fit.proposeDimensions();
    if (!dims || !dims.cols || !dims.rows) return;
    this.term?.resize(dims.cols, dims.rows);
    this.dc.send(JSON.stringify({ kind: "resize", cols: dims.cols, rows: dims.rows }));
  }

  /** Detach and tear down (session end). */
  close() {
    this.resizeObs?.disconnect();
    this.resizeObs = null;
    try {
      this.dc?.close();
    } catch {
      /* already gone */
    }
    this.dc = null;
    this.term?.dispose();
    this.term = null;
    this.fit = null;
    this.pending = [];
    this.emit(initialTermState());
  }

  private emit(s: TermState) {
    this.onState?.(s);
  }
}
