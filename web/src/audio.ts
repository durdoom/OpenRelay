// or-audio controller session (ADR-009 M4c): one-way host→controller
// 48 kHz mono s16le PCM, ~20 ms frames, played through WebAudio. The
// AudioWorklet processor receives raw frames via port messages and
// feeds a ring of s16→f32 samples; playback pulls at real time and the
// UI shows a live frames counter. Browsers require a user gesture for
// audio, hence the explicit Start audio button. The channel may be a
// relay-tunnel VirtualChan (ADR-010 amendment 3).
import type { Chan } from "./chan";

export type AudioState = {
  /** Channel open and capture confirmed. */
  on: boolean;
  /** Host answered unsupported/unavailable. */
  dead: boolean;
  /** Frames received (updated ~4×/s). */
  frames: number;
  /** Human notice (denials, closure). */
  note: string | null;
};

export const initialAudioState = (): AudioState => ({
  on: false,
  dead: false,
  frames: 0,
  note: null,
});

const workletSrc = `
class ORAudio extends AudioWorkletProcessor {
  constructor() {
    super();
    this.ring = new Float32Array(48000);
    this.w = 0; // write pos
    this.r = 0; // read pos
    this.port.onmessage = (e) => {
      const buf = e.data;
      if (!(buf instanceof ArrayBuffer)) return;
      const view = new DataView(buf);
      const n = buf.byteLength >> 1;
      for (let i = 0; i < n; i++) {
        const s = view.getInt16(i * 2, true) / 32768;
        this.ring[this.w % 48000] = s;
        this.w++;
      }
    };
  }
  process(_inputs, outputs) {
    const out = outputs[0][0];
    for (let i = 0; i < out.length;  ) {
      if (this.r === this.w) { out[i++] = 0; continue; } // underrun → silence
      out[i++] = this.ring[this.r % 48000];
      this.r++;
    }
    // Feed the UI-level counter roughly every 50 calls (~0.25 s).
    if (++this._c >= 50) { this._c = 0; this.port.postMessage(this.w); }
  }
}
registerProcessor('or-audio', ORAudio);
`;

export class AudioSession {
  private ctx: AudioContext | null = null;
  private node: AudioWorkletNode | null = null;
  private dest: MediaStreamAudioDestinationNode | null = null;
  private dc: Chan | null = null;
  private frames = 0;
  private denied = false;
  private closed = false;
  onState: ((s: AudioState) => void) | null = null;
  /** Called on dc.onopen to create the channel lazily; return null to abort. */
  factory: (() => Chan | null) | null = null;

  /**
   * The live audio as a MediaStreamTrack for consumers like the
   * recorder (M4d); null until playback is running.
   */
  get mediaTrack(): MediaStreamTrack | null {
    return this.dest?.stream.getAudioTracks()[0] ?? null;
  }

  private emit(patch: Partial<AudioState>) {
    this.onState?.({
      on: this.on,
      dead: this.dead,
      frames: this.frames,
      note: this._note,
      ...patch,
    });
  }
  private get on() {
    return !!this.dc && !this.denied && !this.closed;
  }
  private get dead() {
    return this.denied || this.closed;
  }
  private _note: string | null = null;

  /** Start audio: create the or-audio channel and start playback. */
  start() {
    if (this.dc) return;
    const dc = this.factory?.() ?? null;
    if (!dc) {
      this._note = "session is closed";
      this.emit({});
      return;
    }
    dc.binaryType = "arraybuffer";
    const opened = () => {
      this.dc = dc;
      void this.beginPlayback();
    };
    // A relay-tunnel VirtualChan can already be open when start() binds
    // (the hub opens channels as soon as the session is confirmed).
    if (dc.readyState === "open") {
      opened();
    } else {
      dc.onopen = opened;
    }
    dc.onmessage = (ev) => {
      if (typeof ev.data === "string") {
        // Host notice: audio-unsupported / audio-unavailable.
        let reason = "unavailable";
        try {
          reason = (JSON.parse(ev.data) as { reason?: string }).reason ?? reason;
        } catch {
          /* keep default */
        }
        this.denied = true;
        this._note = `host: audio ${reason}`;
        this.dc?.close();
        this.dc = null;
        this.emit({ dead: true });
        return;
      }
      if (!(ev.data instanceof ArrayBuffer)) return;
      this.frames++;
      this.node?.port.postMessage(ev.data, [ev.data]);
      if (this.frames % 4 === 0) this.emit({});
    };
    dc.onclose = () => {
      this.dc = null;
      if (!this.denied) this._note = "audio channel closed";
      this.closed = true;
      this.emit({ dead: true });
      void this.stopPlayback();
    };
    this.emit({});
  }

  /** Builds the AudioContext + worklet once; resumes on gesture. */
  private async beginPlayback() {
    try {
      const ctx =
        this.ctx ?? new AudioContext({ sampleRate: 48000, latencyHint: "interactive" });
      this.ctx = ctx;
      if (!this.node) {
        const blob = new Blob([workletSrc], { type: "application/javascript" });
        const url = URL.createObjectURL(blob);
        await ctx.audioWorklet.addModule(url);
        URL.revokeObjectURL(url);
        this.node = new AudioWorkletNode(ctx, "or-audio");
        this.node.connect(ctx.destination);
        // Tap the same audio into a MediaStream destination for the
        // recorder (M4d) without affecting speakers.
        this.dest = ctx.createMediaStreamDestination();
        this.node.connect(this.dest);
        this.node.port.onmessage = (e) => {
          if (typeof e.data === "number") this.emit({});
        };
      }
      await ctx.resume();
      this._note = null;
      this.emit({});
    } catch (e) {
      this._note = `audio init failed: ${String(e)}`;
      this.emit({ dead: true });
    }
  }

  private async stopPlayback() {
    this.node?.disconnect();
    this.node = null;
    this.dest = null;
    if (this.ctx) {
      await this.ctx.close().catch(() => {});
      this.ctx = null;
    }
  }

  /** Stop audio and close the channel (host kills the capture). */
  close() {
    if (this.dc) {
      this.dc.onclose = null;
      this.dc.close();
      this.dc = null;
    }
    this.closed = true;
    void this.stopPlayback();
    this.emit({ dead: true });
  }
}
