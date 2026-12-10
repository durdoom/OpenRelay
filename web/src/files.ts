// Controller side of the ADR-009 M4a file-transfer protocol on the
// or-files DataChannel: JSON control envelopes (text frames) plus bare
// 16 KiB payload chunks (binary frames). One transfer per direction.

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
  const d = await crypto.subtle.digest("SHA-256", buf);
  return Array.from(new Uint8Array(d), (b) => b.toString(16).padStart(2, "0")).join("");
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
  private dc: RTCDataChannel | null = null;
  private seq = 0;
  // Upload in flight: id → payload + digest (chunk loop runs detached).
  private up: { id: string; name: string; buf: ArrayBuffer } | null = null;
  // Download in flight: id → accumulated bytes.
  private down: { id: string; name: string; size: number; parts: ArrayBuffer[]; received: number } | null = null;
  private replyTimer: number | null = null;
  onState: ((s: FilesState) => void) | null = null;
  st: FilesState = initialFilesState();

  attach(dc: RTCDataChannel) {
    this.dc = dc;
    dc.binaryType = "arraybuffer";
    dc.onopen = () => {
      this.st = { ...this.st, open: true };
      this.emit();
      this.refresh();
    };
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
