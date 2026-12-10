// Session recording (ADR-009 M4d): MediaRecorder over the projection
// canvas (plus the audio track when audio is on). Web-only — the host
// never knows. The clip finalizes on stop or when the session ends and
// downloads as a .webm.

export type RecState = {
  /** Recording right now. */
  rec: boolean;
  /** Finalization/download done after a recording. */
  saved: boolean;
  note: string | null;
};

export const initialRecState = (): RecState => ({ rec: false, saved: false, note: null });

export class Recorder {
  private mr: MediaRecorder | null = null;
  private chunks: Blob[] = [];
  private stream: MediaStream | null = null;
  onState: ((s: RecState) => void) | null = null;
  private _note: string | null = null;

  private emit(patch?: Partial<RecState>) {
    this.onState?.({
      rec: this.mr !== null && this.mr.state === "recording",
      saved: this._saved,
      note: this._note,
      ...patch,
    });
  }
  private _saved = false;

  /** Start recording a canvas (and optional audio track). */
  start(canvas: HTMLCanvasElement, audio: MediaStreamTrack | null) {
    if (this.mr) return;
    if (typeof MediaRecorder === "undefined") {
      this._note = "MediaRecorder unsupported in this browser";
      this.emit();
      return;
    }
    try {
      const stream = canvas.captureStream(15);
      if (audio) stream.addTrack(audio);
      this.stream = stream;
      const mime = MediaRecorder.isTypeSupported("video/webm;codecs=vp8,opus")
        ? "video/webm;codecs=vp8,opus"
        : "video/webm";
      this.chunks = [];
      this._saved = false;
      const mr = new MediaRecorder(stream, { mimeType: mime, videoBitsPerSecond: 2_500_000 });
      mr.ondataavailable = (e) => {
        if (e.data.size > 0) this.chunks.push(e.data);
      };
      mr.onstop = () => this.finalize();
      mr.start(1000); // 1 s chunks — crash-friendly
      this.mr = mr;
      this._note = null;
      this.emit();
    } catch (e) {
      this._note = `recorder start failed: ${String(e)}`;
      this.emit();
    }
  }

  /** Attach the audio track mid-recording (Start audio after REC). */
  addAudio(track: MediaStreamTrack) {
    if (this.stream && this.mr) {
      this.stream.addTrack(track);
    }
  }

  /** True while a recording is active. */
  get active() {
    return this.mr !== null;
  }

  /** Stop and download; safe to call twice or when never started. */
  stop() {
    if (this.mr && this.mr.state !== "inactive") {
      this.mr.stop(); // onstop → finalize
      return;
    }
    this.finalize();
  }

  private finalize() {
    this.mr = null;
    if (this.chunks.length === 0) {
      this.emit();
      return;
    }
    const blob = new Blob(this.chunks, { type: "video/webm" });
    this.chunks = [];
    this.stream?.getTracks().forEach((t) => t.stop());
    this.stream = null;
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `openrelay-${new Date().toISOString().replace(/[:.]/g, "-")}.webm`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 5000);
    this._saved = true;
    this.emit();
  }
}
