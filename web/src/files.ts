// Controller side of the ADR-009 M4a file-transfer protocol on the
// or-files DataChannel: JSON control envelopes (text frames) plus bare
// 16 KiB payload chunks (binary frames). One transfer per direction.
// The channel is an RTCDataChannel (p2p) or a relay-tunnel VirtualChan
// (ADR-010 amendment 3) — both satisfy the Chan surface.
import type { Chan } from "./chan";

export type FileEntry = { name: string; size: number };

export type FilesState = {
  open: boolean;
  dir: string | null;
  entries: FileEntry[] | null;
  busy: null | { name: string; direction: "up" | "down"; received: number; total: number };
  error: string | null;
};

export function initialFilesState(): FilesState {
  return { open: false, dir: null, entries: null, busy: null, error: null };
}

const CHUNK = 16 * 1024;
const REPLY_TIMEOUT_MS = 10000;

async function sha256Hex(buf: ArrayBuffer): Promise<string> {
  // crypto.subtle only exists in secure contexts (HTTPS or localhost);
  // LAN deployments commonly use plain http://host:8080, so fall back to
  // a compact JS implementation there.
  if (typeof crypto !== "undefined" && crypto.subtle) {
    const d = await crypto.subtle.digest("SHA-256", buf);
    return Array.from(new Uint8Array(d), (b) => b.toString(16).padStart(2, "0")).join("");
  }
  return jsSha256Hex(new Uint8Array(buf));
}

const K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

/** SHA-256 of one buffer, hex-encoded; pure JS (insecure-context path). */
function jsSha256Hex(data: Uint8Array): string {
  const bitLen = data.length * 8;
  const withPad = ((data.length + 8 >> 6) + 1) << 6; // +len block fits
  const m = new Uint8Array(withPad);
  m.set(data);
  m[data.length] = 0x80;
  // Big-endian 64-bit length in the final block.
  const dv = new DataView(m.buffer);
  dv.setUint32(withPad - 4, bitLen >>> 0);
  dv.setUint32(withPad - 8, Math.floor(bitLen / 0x100000000));

  const h = new Uint32Array([
    0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
  ]);
  const w = new Uint32Array(64);
  for (let off = 0; off < withPad; off += 64) {
    for (let i = 0; i < 16; i++) w[i] = dv.getUint32(off + i * 4);
    for (let i = 16; i < 64; i++) {
      const s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >>> 3);
      const s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >>> 10);
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }
    let [a, b, c, d, e, f, g, hh] = h;
    for (let i = 0; i < 64; i++) {
      const S1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
      const ch = (e & f) ^ (~e & g);
      const t1 = (hh + S1 + ch + K[i] + w[i]) >>> 0;
      const S0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
      const maj = (a & b) ^ (a & c) ^ (b & c);
      const t2 = (S0 + maj) >>> 0;
      hh = g; g = f; f = e;
      e = (d + t1) >>> 0;
      d = c; c = b; b = a;
      a = (t1 + t2) >>> 0;
    }
    h[0] = (h[0] + a) >>> 0; h[1] = (h[1] + b) >>> 0; h[2] = (h[2] + c) >>> 0; h[3] = (h[3] + d) >>> 0;
    h[4] = (h[4] + e) >>> 0; h[5] = (h[5] + f) >>> 0; h[6] = (h[6] + g) >>> 0; h[7] = (h[7] + hh) >>> 0;
  }
  const out = new Uint8Array(32);
  const odv = new DataView(out.buffer);
  for (let i = 0; i < 8; i++) odv.setUint32(i * 4, h[i]); // big-endian words
  return Array.from(out, (b) => b.toString(16).padStart(2, "0")).join("");
}

function rotr(x: number, n: number): number {
  return ((x >>> n) | (x << (32 - n))) >>> 0;
}

function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1048576) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1073741824) return `${(n / 1048576).toFixed(1)} MB`;
  return `${(n / 1073741824).toFixed(2)} GB`;
}

type Control = {
  kind: string;
  id?: string;
  name?: string;
  size?: number;
  sha256?: string;
  received?: number;
  error?: string;
  dir?: string;
  entries?: FileEntry[];
};

export class FileTransfer {
  private dc: Chan | null = null;
  private seq = 0;
  // Upload in flight: id → payload + digest (chunk loop runs detached).
  private up: { id: string; name: string; buf: ArrayBuffer } | null = null;
  // Download in flight: id → accumulated bytes.
  private down: { id: string; name: string; size: number; parts: ArrayBuffer[]; received: number } | null = null;
  private replyTimer: number | null = null;
  onState: ((s: FilesState) => void) | null = null;
  st: FilesState = initialFilesState();

  attach(dc: Chan) {
    this.dc = dc;
    dc.binaryType = "arraybuffer";
    const opened = () => {
      this.st = { ...this.st, open: true };
      this.emit();
      this.refresh();
    };
    // A relay-tunnel VirtualChan may already be open when attach lands
    // (the hub opens it the moment the session is confirmed — before
    // the panel binds): DataChannel.onopen never fires retroactively.
    if (dc.readyState === "open") {
      opened();
    } else {
      dc.onopen = opened;
    }
    dc.onclose = () => {
      this.st = { ...this.st, open: false };
      this.emit();
    };
    dc.onmessage = (ev) => {
      if (typeof ev.data === "string") {
        this.onControl(JSON.parse(ev.data) as Control);
      } else {
        this.onChunk(ev.data as ArrayBuffer);
      }
    };
  }

  private emit() {
    this.onState?.({ ...this.st });
  }

  private setBusy(name: string, direction: "up" | "down", received: number, total: number) {
    this.st.busy = { name, direction, received, total };
    this.emit();
  }

  private armTimeout(what: string) {
    if (this.replyTimer !== null) window.clearTimeout(this.replyTimer);
    this.replyTimer = window.setTimeout(() => {
      this.fail(`${what}: host did not answer (file transfer unavailable on this host?)`);
    }, REPLY_TIMEOUT_MS);
  }

  private fail(msg: string) {
    if (this.replyTimer !== null) {
      window.clearTimeout(this.replyTimer);
      this.replyTimer = null;
    }
    this.up = null;
    this.down = null;
    this.st.busy = null;
    this.st.error = msg;
    this.emit();
  }

  private send(c: Record<string, unknown>): boolean {
    const dc = this.dc;
    if (!dc || dc.readyState !== "open") return false;
    dc.send(JSON.stringify(c));
    return true;
  }

  /** Request the transfer directory listing. */
  refresh() {
    if (!this.send({ kind: "file-list" })) return;
    this.armTimeout("list");
  }

  /** Upload one file: offer → accept → chunk stream → complete. */
  async upload(file: File) {
    if (this.st.busy) {
      this.fail("another transfer is in progress");
      return;
    }
    let buf: ArrayBuffer;
    let sha: string;
    try {
      buf = await file.arrayBuffer();
      sha = await sha256Hex(buf);
    } catch (e) {
      this.fail(`read failed: ${String(e)}`);
      return;
    }
    const id = `u-${++this.seq}`;
    this.up = { id, name: file.name, buf };
    this.setBusy(file.name, "up", 0, buf.byteLength);
    if (!this.send({ kind: "file-offer", id, name: file.name, size: buf.byteLength, sha256: sha })) {
      this.fail("file channel is not open");
      return;
    }
    this.armTimeout("upload");
  }

  /** Download one entry: fetch → accept → chunks → complete (digest verified). */
  download(entry: FileEntry) {
    if (this.st.busy) {
      this.fail("another transfer is in progress");
      return;
    }
    const id = `d-${++this.seq}`;
    this.down = { id, name: entry.name, size: entry.size, parts: [], received: 0 };
    this.setBusy(entry.name, "down", 0, entry.size);
    if (!this.send({ kind: "file-fetch", id, name: entry.name })) {
      this.fail("file channel is not open");
      return;
    }
    this.armTimeout("download");
  }

  private onControl(c: Control) {
    if (this.replyTimer !== null) {
      window.clearTimeout(this.replyTimer);
      this.replyTimer = null;
    }
    switch (c.kind) {
      case "file-list":
        this.st.dir = c.dir ?? null;
        this.st.entries = c.entries ?? [];
        this.st.error = null;
        this.emit();
        return;
      case "file-accept":
        if (this.up && c.id === this.up.id) {
          void this.pumpUpload();
        }
        return;
      case "file-progress":
        if (this.up && c.id === this.up.id) {
          this.setBusy(this.up.name, "up", c.received ?? 0, this.up.buf.byteLength);
        } else if (this.down && c.id === this.down.id) {
          this.setBusy(this.down.name, "down", c.received ?? 0, this.down.size);
        }
        return;
      case "file-complete":
        this.onComplete(c);
        return;
      case "file-error":
        this.fail(c.error ?? "transfer failed");
        return;
      default:
    }
  }

  private async pumpUpload() {
    const up = this.up;
    const dc = this.dc;
    if (!up || !dc) return;
    const view = new Uint8Array(up.buf);
    for (let off = 0; off < view.byteLength; off += CHUNK) {
      while (dc.bufferedAmount > 4 * 1024 * 1024) {
        await new Promise((r) => setTimeout(r, 10));
      }
      dc.send(view.slice(off, off + CHUNK));
    }
  }

  private onChunk(data: ArrayBuffer) {
    const down = this.down;
    if (!down) return;
    down.parts.push(data);
    down.received += data.byteLength;
    this.setBusy(down.name, "down", down.received, down.size);
  }

  private async onComplete(c: Control) {
    if (this.up && c.id === this.up.id) {
      this.up = null;
      this.st.busy = null;
      this.st.error = null;
      this.emit();
      this.refresh();
      return;
    }
    if (this.down && c.id === this.down.id) {
      const parts = this.down.parts.map((p) => new Uint8Array(p));
      const total = parts.reduce((n, p) => n + p.byteLength, 0);
      const all = new Uint8Array(total);
      let off = 0;
      for (const p of parts) {
        all.set(p, off);
        off += p.byteLength;
      }
      const got = await sha256Hex(all.buffer);
      if (c.sha256 && got !== c.sha256.toLowerCase()) {
        this.fail("download digest mismatch");
        return;
      }
      const url = URL.createObjectURL(new Blob([all.buffer], { type: "application/octet-stream" }));
      const a = document.createElement("a");
      a.href = url;
      a.download = this.down.name;
      a.click();
      setTimeout(() => URL.revokeObjectURL(url), 5000);
      this.down = null;
      this.st.busy = null;
      this.st.error = null;
      this.emit();
      this.refresh();
    }
  }
}

export { fmtBytes };
