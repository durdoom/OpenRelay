// Reassembles the chunked JPEG frame stream produced by the agent
// (ADR-003): [u32 seq][u8 flags][u16 idx][u16 count][u16 len] + payload.
// Mirrors openrelay/agent/frames; the DataChannel is ordered+reliable.

export const HEADER = 13;
export const FLAG_FIRST = 1;
export const FLAG_LAST = 2;
export const MAX_FRAME = 8 * 1024 * 1024;

// ORT1 tile-delta frames (agent/capture tiles.go): magic(4)+imgW(2)+
// imgH(2)+tile(1)+count(2), then count entries of tx(2)+ty(2)+len(2)
// and the concatenated per-tile JPEGs. A keyframe is a plain JPEG the
// receiver sniffs by its FFD8 marker.
export const ortHeaderLen = 11;

export class FrameReassembler {
  private buf: Uint8Array[] = [];
  private bufLen = 0;
  private seq = 0;
  private count = 0;
  private got = 0;
  private active = false;
  /** Bumped whenever incoming chunks stop matching the frame in flight —
   * the receiver uses it to ask for a keyframe (loss recovery). */
  resyncs = 0;

  /** Returns a complete JPEG payload, or null while mid-frame. */
  feed(chunk: Uint8Array): Uint8Array | null {
    if (chunk.byteLength < HEADER) return null;
    const view = new DataView(chunk.buffer, chunk.byteOffset, chunk.byteLength);
    const seq = view.getUint32(0);
    const flags = chunk[4];
    const idx = view.getUint16(5);
    const count = view.getUint16(7);
    const len = view.getUint16(11);
    if (chunk.byteLength - HEADER !== len) return null;
    if (count === 0 || idx >= count) return null;

    if (!this.active) {
      if (!(flags & FLAG_FIRST)) return null; // stale chunk after a drop
      this.active = true;
      this.seq = seq;
      this.count = count;
      this.got = 0;
      this.buf = [];
      this.bufLen = 0;
    } else if (seq !== this.seq) {
      // Missed frame boundary: resynchronize at the next first chunk.
      this.active = false;
      this.resyncs++;
      return this.feed(chunk);
    }

    if (idx !== this.got) {
      this.active = false;
      this.resyncs++;
      return null;
    }
    this.got++;
    if (this.bufLen + len > MAX_FRAME || this.got > this.count) {
      this.active = false;
      this.resyncs++;
      return null;
    }
    this.buf.push(chunk.slice(HEADER));
    this.bufLen += len;

    if (flags & FLAG_LAST) {
      const out = new Uint8Array(this.bufLen);
      let off = 0;
      for (const part of this.buf) {
        out.set(part, off);
        off += part.byteLength;
      }
      this.active = false;
      this.buf = [];
      this.bufLen = 0;
      return out;
    }
    return null;
  }
}
