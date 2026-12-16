import { useEffect, useRef, useState } from "preact/hooks";
import { clearToken, controllerAuth, controllerAuthViaAdmin, authHeaders, listDevices, storedToken, Signal, type Device, type DisplayInfo, type Envelope } from "./signal";
import { FrameReassembler, ortHeaderLen } from "./frames";
import { ChanHub, TAG_FILES, TAG_TERM, TAG_AUDIO } from "./chan";
import { FileTransfer, fmtBytes, initialFilesState, type FilesState } from "./files";
import { TermSession, initialTermState, type TermState } from "./term";
import { AudioSession, initialAudioState, type AudioState } from "./audio";
import { Recorder, initialRecState, type RecState } from "./recorder";

type Stats = {
  version: string;
  go_version: string;
  uptime_seconds: number;
  connections: { hosts: number; controllers: number };
  messages: {
    hello_total: number;
    relayed_total: number;
    relay_errors_total: number;
  };
};

type Phase =
  | { kind: "idle" }
  | { kind: "connecting"; device: Device }
  | { kind: "streaming"; device: Device };

const ICE_NOTE = new Map<string, string>([
  ["checking", "connecting…"],
  ["connected", "ice connected"],
  ["failed", "connection failed (firewall on the host blocking UDP?)"],
  ["disconnected", "connection lost"],
  ["closed", "connection closed"],
]);

export function App() {
  /** Entry gate (ADR-015): until the browser proves it may see anything
   * (a stored view token, or a silent mint off the admin session), the
   * app renders nothing and — on failure — redirects to the admin
   * login. The device list and stats are server-gated anyway. */
  const [gated, setGated] = useState(true);
  const gatedRef = useRef(true);
  const [stats, setStats] = useState<Stats | null>(null);
  const [devices, setDevices] = useState<Device[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [phase, setPhase] = useState<Phase>({ kind: "idle" });
  /** Controller access (ADR-012): the admin TOTP code entered once per
   * browser (30-day token). Need-code shows the entry form. */
  const [accessCode, setAccessCode] = useState("");
  const [needCode, setNeedCode] = useState(false);
  const [codeBusy, setCodeBusy] = useState(false);
  /** Device waiting behind the access form (clicked View first). */
  const [pendingDevice, setPendingDevice] = useState<Device | null>(null);
  const [streamNote, setStreamNote] = useState<string | null>(null);
  const [streamStats, setStreamStats] = useState<{ frames: number; bytes: number }>({
    frames: 0,
    bytes: 0,
  });
  const [controlOn, setControlOn] = useState(false);
  const [hudOn, setHudOn] = useState(false);
  const [hud, setHud] = useState<ReturnType<ActiveSession["stats"]> | null>(null);
  /** Multi-monitor: the host's displays (selector) and the one shown.
   * dispRef persists the choice across reconnects of the same session. */
  const [displays, setDisplays] = useState<DisplayInfo[]>([]);
  const [activeDisp, setActiveDisp] = useState(0);
  const dispRef = useRef(0);
  /** The login session this view targets (session targeting): set by
   * startSession, read by every offer attempt of the view session. */
  const sessRef = useRef("");
  /** Clipboard sync: banner text shown for host-side clipboard fetches. */
  const [clipText, setClipText] = useState<string | null>(null);
  const [clipErr, setClipErr] = useState<string | null>(null);
  const [cursor, setCursor] = useState<{ x: number; y: number; emb: boolean } | null>(null);
  /** Local-echo cursor while controlling: positioned imperatively (no
   * re-render) at the local pointer, so the pointer feels instant even
   * though host frames arrive one network round trip later. */
  const echoRef = useRef<SVGSVGElement | null>(null);
  const [files, setFiles] = useState<FilesState>(initialFilesState());
  const [term, setTerm] = useState<TermState>(initialTermState());
  const [audio, setAudio] = useState<AudioState>(initialAudioState());
  const [rec, setRec] = useState<RecState>(initialRecState());
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const boxRef = useRef<HTMLDivElement>(null);
  const sessionRef = useRef<ActiveSession | null>(null);
  const chanHubRef = useRef<ChanHub | null>(null);
  const ftRef = useRef<FileTransfer | null>(null);
  const termRef = useRef<TermSession | null>(null);
  const termHostRef = useRef<HTMLDivElement>(null);
  const audioRef = useRef<AudioSession | null>(null);
  const recRef = useRef<Recorder | null>(null);
  /** Session generation: every startSession/stopSession bumps it; dial
   * attempts and the retry loop bail out when theirs is stale. */
  const sessionGen = useRef(0);

  // Server status + device list poll.
  useEffect(() => {
    let alive = true;
    let tickBad = false; // the poll clears only its own error, not one
    const tick = async () => {
      if (gatedRef.current) return; // gate not passed yet: fetches 401
      try {
        const [s, d] = await Promise.all([
          fetch("/stats", { headers: authHeaders() }).then((r) => {
            if (!r.ok) throw new Error(`HTTP ${r.status}`);
            return r.json() as Promise<Stats>;
          }),
          listDevices(),
        ]);
        if (alive) {
          setStats(s);
          setDevices(d);
          if (tickBad) {
            tickBad = false;
            setError(null);
          }
        }
      } catch (e) {
        tickBad = true;
        if (alive) setError(e instanceof Error ? e.message : String(e));
      }
    };
    tick();
    const timer = setInterval(tick, 2000);
    return () => {
      alive = false;
      clearInterval(timer);
    };
  }, []);

  // Single entry (ADR-015): this browser may already hold the admin
  // session cookie (the operator logged into /admin/) — mint the view
  // token silently, then honor the admin UI's View deep-link
  // (/?device=<id>) by starting that session straight away. Without a
  // token and without an admin session there is NOTHING to show:
  // redirect to the admin login.
  const bootOnce = useRef(false);
  useEffect(() => {
    if (bootOnce.current) return;
    bootOnce.current = true;
    const go = async () => {
      if (!storedToken()) {
        const tok = await controllerAuthViaAdmin();
        if (!tok) {
          location.href = "/admin/";
          return;
        }
      }
      gatedRef.current = false;
      setGated(false);
      const params = new URLSearchParams(location.search);
      const want = params.get("device");
      const wantSession = params.get("session") ?? "";
      if (want) {
        const tryStart = async (tries: number) => {
          // Read fresh state: this closure's `devices` stays null forever.
          const list = await listDevices().catch(() => null);
          const dev = (list ?? []).find((d) => d.id === want);
          if (dev) {
            void startSession(dev, wantSession);
          } else if (tries > 0) {
            setTimeout(() => void tryStart(tries - 1), 1500);
          } else {
            setError(`device from the link not found: ${want}`);
          }
        };
        // Give the silent mint a moment, then keep looking while the
        // device list resolves.
        setTimeout(() => void tryStart(20), 800);
      }
    };
    void go();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // Stream HUD poll: fps/bandwidth are computed by the session between
  // polls, so a steady 500 ms cadence gives a ~1 s rolling window.
  useEffect(() => {
    if (!hudOn) return;
    const iv = setInterval(() => {
      const s = sessionRef.current;
      if (s) setHud(s.stats());
    }, 500);
    return () => clearInterval(iv);
  }, [hudOn]);

  // Close any active session on unmount.
  useEffect(() => () => sessionRef.current?.stop(), []);

  const startSession = async (device: Device, session = "") => {
    setError(null);
    setStreamNote(null);
    // A fresh session starts on the default display; the selector
    // refills from the answer.
    dispRef.current = 0;
    setDisplays([]);
    setActiveDisp(0);
    // Session targeting: the picked login session rides every offer of
    // this view session ("" = the console, the historical default).
    sessRef.current = session;
    // Access gate first: without a token the hub rejects the hello, so
    // surface the code form instead of a doomed connection.
    if (!storedToken()) {
      setPendingDevice(device);
      setNeedCode(true);
      setPhase({ kind: "idle" });
      return;
    }
    setPhase({ kind: "connecting", device });

    // Session generation: bumped by stopSession and by a fresh
    // startSession — in-flight dial attempts and the retry loop check it
    // and bail out instead of resurrecting a session the user killed.
    const gen = ++sessionGen.current;
    let endedReason = "";
    let openedOnce = false;
    /** Last session-denied reason this session saw (session targeting). */
    let deniedReason = "";

    // dial builds one full attempt (signaling + peer connection + side
    // panels), sends the offer and stays pending while the attempt
    // lives; it resolves with the death reason. A signaling drop, an
    // offer that never gets an answer, host-initiated end and an
    // expired token are the exits. `relayOnly` skips the p2p attempt.
    const dial = (relayOnly: boolean) => {
      type Death = "closed" | "timeout" | "auth" | "ended" | "denied";
      return new Promise<Death>((resolve) => {
        const sig = new Signal();
        const pc = new RTCPeerConnection({ iceServers: [] });
        // The canvas mounts after the phase switch below, so resolve it lazily.
        const session = new ActiveSession(
          sig,
          pc,
          device.id,
          () => canvasRef.current,
          setStreamNote,
        );
        sessionRef.current = session;

        // Side-channel tunnel (ADR-010 amendment 3): in relay mode files/
        // term/audio ride the signaling WebSocket through virtual channels.
        // Envelopes tagged with ch belong to the tunnel, everything else to
        // the media session.
        const chanHub = new ChanHub(
          sig,
          () => device.id,
          () => session.relayReady,
        );
        chanHubRef.current = chanHub;
        sig.onEnvelope = (e) => {
          if (e.type === "relay") {
            const p = e.payload as { ch?: string; text?: string; data?: string };
            if (p.ch) {
              if (p.text !== undefined) chanHub.dispatchText(p.ch, p.text);
              else if (p.data) chanHub.dispatchB64(p.ch, p.data);
              return;
            }
          }
          // Session targeting: a host that cannot serve the asked login
          // session ends the attempt instead of letting the retry loop
          // hammer a denial.
          if (e.type === "ctrl") {
            const p = e.payload as { event?: string; reason?: string };
            if (p.event === "session-denied") {
              deniedReason = p.reason ?? "unknown";
              resolve("denied");
            }
          }
          session.onEnvelope(e);
        };
        sig.onBinaryRelay = (data) => session.onBinaryRelay(data);
        sig.onChanRelay = (tag, data) => chanHub.dispatchBinary(tag, data);

        // Watchdog: an offer that never opens (device offline, hub
        // restarting) resolves as a timeout so the retry loop redials.
        let openedWatch: number | null = null;
        const armWatch = (ms: number) => {
          openedWatch = window.setTimeout(() => {
            if (!session.opened) resolve("timeout");
          }, ms);
        };

        sig.onClose = () => resolve("closed");

        void (async () => {
          try {
            await sig.connect();
            session.onIce = (c) => sig.ice(device.id, c);
            session.onOpen = () => {
              if (openedWatch !== null) window.clearTimeout(openedWatch);
              openedOnce = true;
              setPhase({ kind: "streaming", device });
              // No setStreamNote(null) here: ActiveSession has just set
              // its own streaming note, which must replace the
              // reconnecting one — clearing would wipe it instead.
            };
            session.onStat = (frames, bytes) => setStreamStats({ frames, bytes });
            session.onCursor = (x, y, emb) => setCursor({ x, y, emb });
            session.onClipboard = async (text) => {
              setClipErr(null);
              try {
                await navigator.clipboard.writeText(text);
                setClipText(null);
              } catch {
                // Insecure context (plain http on a LAN IP) or denied
                // permission: show the text so the user can copy manually.
                setClipText(text);
              }
            };
            session.onClipboardError = (error) => {
              setClipErr(error);
              setTimeout(() => setClipErr(null), 5000);
            };
            session.onAuthNeeded = () => resolve("auth");
            // The host enforced its lifetime limits (ADR-013): the loop
            // stops the controller UI cleanly; the reason arrives with
            // the event.
            session.onEnded = (reason) => {
              endedReason = reason;
              resolve("ended");
            };
            // Multi-monitor: selector data from the answer, authoritative
            // display state from the host's switch confirmations.
            session.onDisplays = (list, active) => {
              setDisplays(list);
              setActiveDisp(active);
              dispRef.current = active;
            };
            session.onDisplay = (n, reason) => {
              if (reason) {
                setStreamNote(`display ${n + 1} unavailable (${reason})`);
              }
              setActiveDisp(n);
              dispRef.current = n;
            };
            const dc = pc.createDataChannel("or1", { ordered: true });
            session.attachDataChannel(dc);

            // Video frames ride a lossy channel (ADR-003): unordered, no
            // retransmits — congestion drops stale frames instead of
            // queueing them behind fresher ones. Agents without support
            // never use it (they keep sending frames over or1); a dropped
            // chunk just skips one frame, and the reassembler resyncs on
            // the next frame head.
            const video = pc.createDataChannel("or-video", { ordered: false, maxRetransmits: 0 });
            session.attachVideoChannel(video);

            // File transfer runs on its own channel (ADR-009 M4a); a host
            // without the service simply never answers (10 s timeout
            // surfaces that in the panel).
            const ft = new FileTransfer();
            ft.onState = (s) => setFiles(s);
            ft.attach(pc.createDataChannel("or-files", { ordered: true }));
            ftRef.current = ft;

            // Terminal (ADR-009 M4b) is lazy: the channel is only created
            // when the operator opens the panel, because the host starts a
            // real shell the moment the channel opens.
            const ts = new TermSession();
            ts.onState = (s) => setTerm(s);
            ts.factory = () => {
              if (pc.connectionState === "closed") return null;
              return pc.createDataChannel("or-term", { ordered: true });
            };
            termRef.current = ts;

            // Audio (ADR-009 M4c) is explicit and lazy: the or-audio
            // channel is only created when the operator clicks Start audio
            // (browsers also require a gesture before any sound).
            const au = new AudioSession();
            au.onState = (s) => setAudio(s);
            au.factory = () => {
              if (pc.connectionState === "closed") return null;
              return pc.createDataChannel("or-audio", { ordered: true });
            };
            audioRef.current = au;

            // Relay sessions (ADR-010 amendment 3): once the host confirms
            // the relay transport, rebind the side panels onto the tunnel —
            // the p2p DataChannels above never open there.
            session.onRelayReady = () => {
              ft.attach(chanHub.make(TAG_FILES));
              ts.factory = () => (session.relayReady ? chanHub.make(TAG_TERM) : null);
              au.factory = () => (session.relayReady ? chanHub.make(TAG_AUDIO) : null);
            };

            if (relayOnly) {
              session.switchToRelay();
              sig.offer(device.id, "", "relay", dispRef.current, sessRef.current);
              armWatch(8000);
              return;
            }

            const offer = await pc.createOffer();
            await pc.setLocalDescription(offer);
            sig.offer(device.id, pc.localDescription!.sdp, "", dispRef.current, sessRef.current);

            // Relay fallback (ADR-010): if ICE cannot connect in time
            // (VPN/NAT topologies where host candidates do not route),
            // retry the whole handshake with transport "relay" and pull
            // the media through the hub — the same fallback RustDesk
            // performs with its relay servers.
            let offered = false;
            const fallback = window.setTimeout(() => {
              if (session.opened || offered || session.transport === "relay") return;
              offered = true;
              session.switchToRelay();
              setStreamNote("p2p failed — retrying through the hub relay…");
              sig.offer(device.id, "", "relay", dispRef.current, sessRef.current);
              armWatch(8000);
            }, 3500);
            const prevOnOpen = session.onOpen;
            session.onOpen = () => {
              window.clearTimeout(fallback);
              prevOnOpen?.();
            };
            armWatch(14000);
          } catch {
            // connect() failed (server down / ws refused): a normal death —
            // the retry loop redials with backoff.
            resolve("closed");
          }
        })();
      });
    };

    // Retry loop (the roadmap auto-reconnect item): a dead signaling
    // socket or a never-opened offer redials with a capped backoff,
    // preferring the transport that worked last. The session object,
    // peer connection and side panels are rebuilt per attempt; the
    // recorder and the canvas survive across attempts.
    let relayOnly = new URLSearchParams(location.search).get("transport") === "relay";
    let delay = 1000;
    for (;;) {
      if (gen !== sessionGen.current) return;
      // Recorder (ADR-009 M4d) captures the canvas locally — one
      // instance spans reconnects so an in-progress clip survives.
      if (!recRef.current) {
        const rc = new Recorder();
        rc.onState = (s) => setRec(s);
        recRef.current = rc;
      }
      const reason = await dial(relayOnly);
      if (gen !== sessionGen.current) return; // user stopped / superseded
      if (reason === "auth") {
        stopSession();
        setStreamNote("access expired — enter the admin code again");
        setNeedCode(true);
        setPendingDevice(device);
        return;
      }
      if (reason === "denied") {
        // Session targeting: the host cannot serve the asked login
        // session (logged off, no user, agent without support).
        // Retrying would hammer a denial — stop and surface it.
        sessionGen.current++;
        sessionRef.current?.stop();
        sessionRef.current = null;
        chanHubRef.current?.closeAll();
        chanHubRef.current = null;
        ftRef.current = null;
        termRef.current?.close();
        termRef.current = null;
        audioRef.current?.close();
        audioRef.current = null;
        setPhase({ kind: "idle" });
        setStreamNote(null);
        setError(
          `session denied (${deniedReason}) — the login session is gone; ` +
            "pick Console or another session in the device list",
        );
        return;
      }
      if (reason === "ended") {
        // Host-initiated end (lifetime limits or an admin kick): tear
        // the transport down but keep the session view on screen — the
        // note with the reason renders inside the streaming layout, so
        // dropping to idle here would hide it (the operator must SEE
        // why the view went away). The close button finishes the stop.
        sessionGen.current++; // the retry loop must not resurrect it
        sessionRef.current?.stop();
        sessionRef.current = null;
        chanHubRef.current?.closeAll();
        chanHubRef.current = null;
        ftRef.current = null;
        termRef.current?.close();
        termRef.current = null;
        audioRef.current?.close();
        audioRef.current = null;
        setStreamNote(`host ended the session (${endedReason || "unknown"})`);
        setControlOn(false);
        setCursor(null);
        setFiles(initialFilesState());
        setTerm(initialTermState());
        setAudio(initialAudioState());
        return;
      }
      // Died mid-session (or never opened): prefer whichever transport
      // was live — a relay session reconnects straight through the hub
      // without burning 3.5 s on hopeless ICE.
      if (sessionRef.current?.transport === "relay") relayOnly = true;
      setStreamNote(
        openedOnce ? "connection lost — reconnecting…" : "host unreachable — retrying…",
      );
      setControlOn(false);
      setCursor(null);
      setFiles(initialFilesState());
      setTerm(initialTermState());
      setAudio(initialAudioState());
      sessionRef.current = null;
      chanHubRef.current = null;
      ftRef.current = null;
      termRef.current = null;
      audioRef.current = null;
      await new Promise((r) => setTimeout(r, delay));
      if (gen !== sessionGen.current) return;
      // A session that actually lived gets a fresh backoff: the next
      // drop is a new incident, not a continuation of the last one.
      if (openedOnce) {
        delay = 1000;
        openedOnce = false;
      } else {
        delay = Math.min(delay * 2, 5000);
      }
    }
  };

  const stopSession = () => {
    sessionGen.current++; // invalidate dial attempts and the retry loop
    sessionRef.current?.stop();
    sessionRef.current = null;
    chanHubRef.current?.closeAll();
    chanHubRef.current = null;
    ftRef.current = null;
    termRef.current?.close();
    termRef.current = null;
    audioRef.current?.close();
    audioRef.current = null;
    recRef.current?.stop(); // finalize + download any in-progress clip
    recRef.current = null;
    setPhase({ kind: "idle" });
    // The View deep-link has served its purpose: drop ?device= so the
    // address bar matches the list on screen and a refresh after the
    // explicit stop lands on the plain list instead of re-dialing the
    // device the user just disconnected from. replaceState — no reload.
    const url = new URL(location.href);
    if (url.searchParams.has("device") || url.searchParams.has("session")) {
      url.searchParams.delete("device");
      url.searchParams.delete("session");
      history.replaceState(null, "", url);
    }
    setStreamNote(null);
    setControlOn(false);
    setCursor(null);
    setDisplays([]);
    setActiveDisp(0);
    dispRef.current = 0;
    setFiles(initialFilesState());
    setTerm(initialTermState());
    setAudio(initialAudioState());
    setRec(initialRecState());
  };

  // Operator home (ADR-015): the viewer is reached via the admin
  // panel's View link, so Disconnect goes back there instead of the
  // bare controller list; without an admin session /admin/ shows the
  // login, which is still the right place to re-enter from.
  const disconnectToAdmin = () => {
    stopSession();
    location.href = "/admin/";
  };

  // Mount the xterm panel on demand (creates the or-term channel, which
  // makes the host spawn the shell).
  const openTerminal = () => {
    const host = termHostRef.current;
    const ts = termRef.current;
    if (!host || !ts || term.open) return;
    ts.open(host);
  };

  // Input capture (ADR-004): while control is on, pointer and keyboard
  // events on the canvas go to the host as text frames on the DataChannel.
  useEffect(() => {
    if (phase.kind === "idle" || !controlOn) return;
    const cv = canvasRef.current;
    const sess = sessionRef.current;
    if (!cv || !sess) return;
    // Show the echo cursor right away at the last known host position,
    // so the pointer never disappears between enabling control and the
    // first local mouse move over the canvas.
    if (echoRef.current && cursor && !cursor.emb) {
      echoRef.current.style.left = `${cursor.x * 100}%`;
      echoRef.current.style.top = `${cursor.y * 100}%`;
      echoRef.current.style.visibility = "visible";
    }

    const norm = (e: PointerEvent) => {
      const r = cv.getBoundingClientRect();
      return {
        x: Math.min(1, Math.max(0, (e.clientX - r.left) / r.width)),
        y: Math.min(1, Math.max(0, (e.clientY - r.top) / r.height)),
      };
    };
    // Throttle mousemove to 25 Hz with trailing-edge delivery.
    let pending: { x: number; y: number } | null = null;
    const timer = window.setInterval(() => {
      if (pending) {
        sess.sendInput({ kind: "mousemove", ...pending });
        pending = null;
      }
    }, 40);
    const onMove = (e: PointerEvent) => {
      const p = norm(e);
      pending = p;
      // Local echo: move the overlay cursor the moment the mouse moves.
      const echo = echoRef.current;
      if (echo) {
        echo.style.left = `${p.x * 100}%`;
        echo.style.top = `${p.y * 100}%`;
        echo.style.visibility = "visible";
      }
    };
    const onLeave = () => {
      if (echoRef.current) echoRef.current.style.visibility = "hidden";
    };
    const onDown = (e: PointerEvent) => {
      // preventDefault below suppresses focus-on-click, so focus the
      // canvas explicitly - otherwise keys keep going to whatever had
      // focus (the fullscreen button, say) and the keyboard seems dead.
      cv.focus();
      if (e.button < 0 || e.button > 2) return;
      sess.sendInput({ kind: "mousemove", ...norm(e) });
      sess.sendInput({ kind: "mousedown", button: e.button });
      e.preventDefault();
    };
    const onUp = (e: PointerEvent) => {
      if (e.button < 0 || e.button > 2) return;
      sess.sendInput({ kind: "mouseup", button: e.button });
      e.preventDefault();
    };
    const onWheel = (e: WheelEvent) => {
      sess.sendInput({ kind: "wheel", dx: e.deltaX, dy: e.deltaY });
      e.preventDefault();
    };
    const onKey = (down: boolean) => (e: KeyboardEvent) => {
      // Dead keys and IME composition: skip entirely — the composed
      // character arrives as its own keydown, and forwarding the dead
      // key would arm the host's dead key too (double accent).
      if (e.isComposing || e.key === "Dead") return;
      // Held VK keys auto-repeat on the host OS; printable characters
      // are typed atomically per keydown, so only their repeats are
      // forwarded.
      const isChar =
        down && !e.ctrlKey && !e.altKey && !e.metaKey && e.key.length === 1;
      if (down && e.repeat && !isChar) return;
      const ev: Record<string, unknown> = {
        kind: down ? "keydown" : "keyup",
        key: e.code,
      };
      // Character path (ADR-006 §1): a printable single character
      // without Ctrl/Alt travels as text, so the host types exactly
      // what this controller's layout produced (Cyrillic, accents,
      // any layout) instead of re-mapping the physical key. Shortcuts
      // keep the VK path.
      if (isChar) ev.text = e.key;
      sess.sendInput(ev);
      e.preventDefault();
      e.stopPropagation();
    };
    const noMenu = (e: Event) => e.preventDefault();

    cv.addEventListener("pointermove", onMove);
    cv.addEventListener("pointerleave", onLeave);
    cv.addEventListener("pointerdown", onDown);
    cv.addEventListener("pointerup", onUp);
    cv.addEventListener("wheel", onWheel, { passive: false });
    cv.addEventListener("contextmenu", noMenu);
    cv.addEventListener("keydown", onKey(true));
    cv.addEventListener("keyup", onKey(false));
    cv.focus();
    return () => {
      window.clearInterval(timer);
      cv.removeEventListener("pointermove", onMove);
      cv.removeEventListener("pointerleave", onLeave);
      cv.removeEventListener("pointerdown", onDown);
      cv.removeEventListener("pointerup", onUp);
      cv.removeEventListener("wheel", onWheel);
      cv.removeEventListener("contextmenu", noMenu);
      cv.removeEventListener("keydown", onKey(true));
      cv.removeEventListener("keyup", onKey(false));
    };
  }, [phase.kind, controlOn]);

  const submitAccessCode = async () => {
    if (!accessCode || !pendingDevice) return;
    setCodeBusy(true);
    setError(null);
    try {
      await controllerAuth(accessCode);
      setAccessCode("");
      setNeedCode(false);
      const dev = pendingDevice;
      setPendingDevice(null);
      void startSession(dev, sessRef.current);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setCodeBusy(false);
    }
  };

  const accessForm = (
    <form
      class="connect"
      onSubmit={(e) => {
        e.preventDefault();
        void submitAccessCode();
      }}
    >
      <input
        inputMode="numeric"
        autoComplete="one-time-code"
        placeholder="admin TOTP code"
        maxlength={6}
        value={accessCode}
        onInput={(e) => setAccessCode((e.target as HTMLInputElement).value.trim())}
        required
      />
      <button type="submit" disabled={codeBusy}>
        {codeBusy ? "checking…" : "Unlock"}
      </button>
      <button
        type="button"
        onClick={() => {
          setNeedCode(false);
          setPendingDevice(null);
        }}
      >
        Cancel
      </button>
    </form>
  );

  const connectForm = (device: Device) => {
    // Session targeting: live login sessions from the hello snapshot.
    // The console entry maps to "" (the default view path); foreign
    // sessions carry their WTS id. Absent list = console only.
    const logins = (device.logins ?? []).filter((l) => l.id !== "console");
    return (
      <form
        class="connect"
        onSubmit={(e) => {
          e.preventDefault();
          const fd = new FormData(e.currentTarget);
          const session = (fd.get("session") as string) ?? "";
          void startSession(device, session);
        }}
      >
        {logins.length > 0 && (
          <select name="session" title="Which login session to view">
            <option value="">Console</option>
            {logins.map((l) => (
              <option value={l.id}>
                {l.user || l.id} ({l.state || "session"})
              </option>
            ))}
          </select>
        )}
        <button type="submit">View</button>
        <button type="button" onClick={() => setPhase({ kind: "idle" })}>
          Cancel
        </button>
      </form>
    );
  };

  // Gated (ADR-015): an anonymous browser sees a blank page for the
  // instant before the redirect to /admin/ — no names, no counts, no
  // server banner.
  if (gated) return <main class="wrap" />;

  return (
    <main class="wrap">
      <h1>OpenRelay</h1>
      <p class="sub">self-hosted remote desktop · controller</p>

      {error && <p class="err">error: {error}</p>}

      {needCode && (
        <section>
          <h2>Access</h2>
          <p class="sub">
            enter the admin TOTP code once — view access lasts 30 days on
            this browser
          </p>
          {accessForm}
        </section>
      )}

      {phase.kind === "idle" && (
        <section>
          <h2>Devices</h2>
          <ul class="devices">
            {(devices ?? []).map((d) => (
              <li key={d.id}>
                <span class="dot" data-online={d.online} />
                <span class="dname">{d.name}</span>
                <span class="dplat">
                  {d.platform} · {d.mode}
                </span>
                {d.online && phase.kind === "idle" && connectForm(d)}
              </li>
            ))}
            {devices && devices.length === 0 && (
              <li class="empty">no known devices yet — start an agent</li>
            )}
          </ul>
        </section>
      )}

      {phase.kind !== "idle" && (
        <section>
          <div class="shead">
            <span>
              {phase.kind === "streaming" ? "Viewing" : "Connecting"}:{" "}
              {phase.device.name}
              {phase.device.mode === "assisted" && " (assisted)"}
            </span>
            <span class="sgroups">
              <button
                class={controlOn ? "ctl on" : "ctl"}
                onClick={() => setControlOn(!controlOn)}
                title="Send mouse and keyboard to the host"
              >
                {controlOn ? "Control: ON" : "Control: off"}
              </button>
              <button
                class={rec.rec ? "ctl rec" : "ctl"}
                onClick={() => {
                  const rc = recRef.current;
                  const cv = canvasRef.current;
                  if (!rc || !cv) return;
                  if (rc.active) {
                    rc.stop();
                  } else {
                    rc.start(cv, audioRef.current?.mediaTrack ?? null);
                  }
                }}
                title="Record the view to a .webm (browser-side only)"
              >
                {rec.rec ? "Stop REC" : "REC"}
              </button>
              <button
                class={hudOn ? "ctl on" : "ctl"}
                onClick={() => {
                  setHudOn(!hudOn);
                  if (hudOn) setHud(null);
                }}
                title="Stream overlay: fps, bandwidth, input round trip"
              >
                HUD
              </button>
              {displays.length > 1 && (
                <span class="dispsel" role="group" aria-label="Host displays">
                  {displays.map((d) => (
                    <button
                      class={activeDisp === d.i ? "ctl on" : "ctl"}
                      onClick={() => {
                        setActiveDisp(d.i);
                        dispRef.current = d.i;
                        sessionRef.current?.switchDisplay(d.i);
                      }}
                      title={`Display ${d.i + 1}${d.primary ? " (primary)" : ""} — ${d.w}×${d.h}`}
                    >
                      {d.i + 1}
                      {d.primary ? "•" : ""}
                    </button>
                  ))}
                </span>
              )}
              <button
                class="ctl"
                onClick={async () => {
                  const s = sessionRef.current;
                  if (!s || !controlOn) return;
                  try {
                    const text = await navigator.clipboard.readText();
                    s.sendClipboard(text);
                  } catch {
                    // Insecure context: ask for the text directly.
                    const pasted = window.prompt("Text to place on the host clipboard:");
                    if (pasted) s.sendClipboard(pasted);
                  }
                }}
                title="Paste your clipboard text into the host (needs Control)"
              >
                ⇥ Paste
              </button>
              <button
                class="ctl"
                onClick={() => {
                  const s = sessionRef.current;
                  if (!s || !controlOn) return;
                  s.fetchClipboard();
                }}
                title="Fetch the host clipboard text (needs Control)"
              >
                ⇤ Copy
              </button>
              <button onClick={disconnectToAdmin}>Disconnect</button>
            </span>
          </div>
          <div class="canvasbox" ref={boxRef}>
            <div class="canvaswrap">
              <canvas
                ref={canvasRef}
                width="1280"
                height="720"
                tabIndex={0}
                style={{ cursor: controlOn ? "none" : "default" }}
              />
              {cursor && !cursor.emb && !controlOn && (
                <svg
                  class="cursorov"
                  style={{ left: `${cursor.x * 100}%`, top: `${cursor.y * 100}%` }}
                  width="22"
                  height="22"
                  viewBox="0 0 22 22"
                >
                  <path
                    d="M4 2 L4 17 L8.2 13.4 L10.8 19.6 L13.6 18.4 L11 12.4 L16.6 12.4 Z"
                    fill="#fff"
                    stroke="#111"
                    stroke-width="1.2"
                  />
                </svg>
              )}
              {controlOn && (
                <svg
                  ref={echoRef}
                  class="cursorov"
                  style={{ visibility: "hidden" }}
                  width="22"
                  height="22"
                  viewBox="0 0 22 22"
                >
                  <path
                    d="M4 2 L4 17 L8.2 13.4 L10.8 19.6 L13.6 18.4 L11 12.4 L16.6 12.4 Z"
                    fill="#fff"
                    stroke="#111"
                    stroke-width="1.2"
                  />
                </svg>
              )}
            </div>
            {controlOn && (
              <div class="ctlbadge">CONTROL — clicks and keys go to the host</div>
            )}
            {hudOn && hud && (
              <div class="hud">
                <div>
                  {hud.transport} · {hud.fps.toFixed(1)} fps ·{" "}
                  {hud.kbps < 1024
                    ? `${hud.kbps.toFixed(0)} KB/s`
                    : `${(hud.kbps / 1024).toFixed(2)} MB/s`}
                </div>
                <div>
                  input:{" "}
                  {hud.rtt != null
                    ? `${hud.rtt} ms${hud.rttMed != null ? ` (med ${hud.rttMed})` : ""}`
                    : "— (awaiting input echo)"}
                </div>
                {hud.perf && (
                  <div>
                    agent: capture {hud.perf.cap} ms · encode {hud.perf.enc} ms
                    {hud.perf.i2f > 0 ? ` · input→frame ${hud.perf.i2f} ms` : ""}
                    {` · ${hud.perf.fps} fps host`}
                    {hud.perf.drop > 0 ? ` · ${hud.perf.drop} dropped` : ""}
                  </div>
                )}
                {hud.perf?.il && hud.perf.il !== "high" && hud.perf.il !== "system" && (
                  <div class="clipbad">
                    integrity: {hud.perf.il} — elevated windows won't receive input
                    (run the agent as a service to fix)
                  </div>
                )}
                <div>
                  {hud.frames} frames · {(hud.bytes / 1048576).toFixed(1)} MB
                </div>
              </div>
            )}
            {rec.rec && <div class="recbadge">● REC</div>}
            {clipErr && <div class="clipbad">clipboard: {clipErr}</div>}
            {clipText != null && (
              <div class="clipbanner">
                <div class="cliphead">
                  host clipboard — press Ctrl+C / copy below
                  <button
                    class="clipx"
                    onClick={() => setClipText(null)}
                    title="Dismiss"
                  >
                    ✕
                  </button>
                </div>
                <textarea
                  class="cliptext"
                  value={clipText}
                  readOnly
                  onFocus={(e) => e.currentTarget.select()}
                />
              </div>
            )}
            <button
              class="fsbtn"
              onClick={() => {
                const box = boxRef.current;
                if (!box) return;
                if (document.fullscreenElement) {
                  void document.exitFullscreen();
                } else {
                  // Clicking the button moved focus here; hand it back
                  // to the canvas once fullscreen is live, or the
                  // keyboard (whose listeners live on the canvas) dies.
                  void box
                    .requestFullscreen()
                    .then(() => {
                      if (controlOn) canvasRef.current?.focus();
                    })
                    .catch(() => {});
                }
              }}
              title="Fullscreen view (Esc to exit)"
            >
              ⛶
            </button>
          </div>
          <p class="note">
            {streamNote ?? ""}
            {streamStats.frames > 0 &&
              ` · ${streamStats.frames} frames · ${
                streamStats.bytes < 1048576
                  ? `${(streamStats.bytes / 1024).toFixed(0)} KB`
                  : `${(streamStats.bytes / 1048576).toFixed(1)} MB`
              }`}
          </p>
          <div class="files">
            <div class="fhead">
              <span>Files</span>
              {files.dir && <span class="fdir">host dir: {files.dir}</span>}
            </div>
            {files.busy && (
              <div class="fbusy">
                {files.busy.direction === "up" ? "↑" : "↓"} {files.busy.name} ·{" "}
                {fmtBytes(files.busy.received)} / {fmtBytes(files.busy.total)}
              </div>
            )}
            {files.error && <div class="ferr">{files.error}</div>}
            <label class="fup">
              <input
                type="file"
                disabled={!!files.busy}
                style={{ display: "none" }}
                onChange={(e) => {
                  const f = (e.target as HTMLInputElement).files?.[0];
                  if (f) {
                    void ftRef.current?.upload(f);
                    (e.target as HTMLInputElement).value = "";
                  }
                }}
              />
              Upload to host
            </label>
            <ul class="flist">
              {(files.entries ?? []).map((e) => (
                <li key={e.name}>
                  <span class="fname">{e.name}</span>
                  <span class="fsize">{fmtBytes(e.size)}</span>
                  <button disabled={!!files.busy} onClick={() => ftRef.current?.download(e)}>
                    Download
                  </button>
                </li>
              ))}
              {files.entries && files.entries.length === 0 && (
                <li class="empty">transfer directory is empty — upload something or drop files there on the host</li>
              )}
            </ul>
          </div>
          <div class="audiopanel">
            <div class="ahead">
              <span>Audio</span>
              {audio.note && <span class="anote">{audio.note}</span>}
              {!audio.on && !audio.note && (
                <button class="abtn" onClick={() => audioRef.current?.start()}>
                  Start audio
                </button>
              )}
              {audio.on && <span class="aon">live · {audio.frames} frames</span>}
            </div>
            <p class="anote2">
              hears the host's playback in real time (session-grade consent, ADR-009)
            </p>
          </div>
          <div class="termpanel">
            <div class="thead">
              <span>Terminal</span>
              {term.dead && <span class="tdenied">session ended</span>}
              {!term.open && (
                <button class="tbtn" onClick={openTerminal}>
                  Open shell
                </button>
              )}
            </div>
            <div
              class="thost"
              ref={termHostRef}
              style={{ display: term.open ? "block" : "none" }}
            />
            {!term.open && (
              <p class="tnote">
                opens a real shell on the host (control-grade consent, ADR-009)
              </p>
            )}
          </div>
        </section>
      )}

      {stats && phase.kind === "idle" && (
        <dl class="grid">
          <div>
            <dt>server</dt>
            <dd>
              {stats.version} ({stats.go_version})
            </dd>
          </div>
          <div>
            <dt>hosts online</dt>
            <dd>{stats.connections.hosts}</dd>
          </div>
          <div>
            <dt>controllers online</dt>
            <dd>{stats.connections.controllers}</dd>
          </div>
        </dl>
      )}

      <footer>
        M4d — view + input control + files + terminal + audio + recording. Access: one admin TOTP
        code per browser (30-day token, ADR-012) — no per-device password. Managed hosts accept
        control; assisted hosts need -allow-input at the agent. Files
        live in the agent's Transfers directory; the terminal runs the agent's -term shell; audio
        mirrors the host's playback; REC captures the view browser-side (ADR-009).
      </footer>
    </main>
  );
}

/** One active view session: signaling + peer connection + canvas painting. */
class ActiveSession {
  private pc: RTCPeerConnection;
  private sig: Signal;
  private peerID: string;
  private getCanvas: () => HTMLCanvasElement | null;
  private note: (s: string) => void;
  private reasm = new FrameReassembler();
  private pendingIce: RTCIceCandidateInit[] = [];
  private remoteSet = false;
  private stopped = false;
  private dc: RTCDataChannel | null = null;
  private frames = 0;
  private bytes = 0;
  /** Resync counter last seen from the reassembler (keyframe requests). */
  private seenResyncs = 0;
  /** Throttle for keyframe-on-demand requests. */
  private lastKeyframeReq = 0;
  /** Persistent tile baseline (ORT1 frames composite onto it). */
  private baseCanvas = document.createElement("canvas");
  private baseCtx: CanvasRenderingContext2D | null = this.baseCanvas.getContext("2d");
  /** Monotonic frame counter; guards stale tile draws/blits. */
  private frameNo = 0;
  /** True after a full frame stamped the baseline; tile deltas only
   * composite onto a proven baseline (a lost frame would leave holes). */
  private baseValid = false;
  /** Recent input round trips (ms) for the HUD, newest last. */
  private rttHist: number[] = [];
  /** Last agent perf envelope: per-leg pipeline latencies (ms) plus
   * the agent-side window fps and dropped-frame count. il is the
   * agent's integrity level — medium means UIPI blocks input into
   * elevated windows (warn in the HUD). */
  perf: {
    cap: number;
    enc: number;
    i2f: number;
    fps: number;
    drop: number;
    il?: string;
  } | null = null;
  /** Poll anchors for the HUD's rolling fps/bandwidth. */
  private pollFrames = 0;
  private pollBytes = 0;
  private pollAt = 0;
  private fps = 0;
  private kbps = 0;
  /** Media transport: p2p WebRTC, or hub relay (ADR-010) after ICE fails. */
  transport: "p2p" | "relay" = "p2p";
  /** True once the host confirmed the session (dc open / relay answer). */
  opened = false;
  /** True when the relay tunnel is usable: side channels (files/term/
   * audio over the hub path) may open their virtual channels. */
  get relayReady(): boolean {
    return this.opened && this.transport === "relay";
  }
  /** Fired when the relay answer confirms the session: the App rebinds
   * the side panels onto the ChanHub tunnel (amendment 3). */
  onRelayReady: (() => void) | null = null;
  onIce: ((c: string) => void) | null = null;
  onOpen: (() => void) | null = null;
  onStat: ((frames: number, bytes: number) => void) | null = null;
  onCursor: ((x: number, y: number, emb: boolean) => void) | null = null;
  onClipboard: ((text: string) => void) | null = null;
  onClipboardError: ((error: string) => void) | null = null;
  /** The hub rejected the hello: the controller token is missing or
   * expired — the App shows the access-code form again (ADR-012). */
  onAuthNeeded: (() => void) | null = null;
  /** The host ended the session itself (lifetime limits, ADR-013:
   * max-duration / idle) — the App stops the controller UI cleanly. */
  onEnded: ((reason: string) => void) | null = null;
  /** Multi-monitor: the answer's selector data — the host's displays
   * and the one now captured. */
  displays: DisplayInfo[] = [];
  activeDisplay = 0;
  onDisplays: ((displays: DisplayInfo[], active: number) => void) | null = null;
  /** Host-confirmed display change (switch accepted or denied). */
  onDisplay: ((display: number, reason: string) => void) | null = null;

  /** Ask the host to capture another display (multi-monitor). View-level:
   * like keyframe requests, no Control toggle involved. The host confirms
   * with a "display" ctrl event. */
  switchDisplay(n: number): boolean {
    return this.sendText(JSON.stringify({ kind: "switch-display", display: n }));
  }

  /** Paste controller text into the host clipboard (control-grade). */
  sendClipboard(text: string): boolean {
    return this.sendText(JSON.stringify({ kind: "clipboard", text }));
  }

  /** Fetch the host clipboard text (control-grade). */
  fetchClipboard(): boolean {
    return this.sendText(JSON.stringify({ kind: "clipboard-fetch" }));
  }

  constructor(
    sig: Signal,
    pc: RTCPeerConnection,
    peerID: string,
    getCanvas: () => HTMLCanvasElement | null,
    note: (s: string) => void,
  ) {
    this.sig = sig;
    this.pc = pc;
    this.peerID = peerID;
    this.getCanvas = getCanvas;
    this.note = note;

    pc.onicecandidate = (ev) => {
      if (ev.candidate) this.onIce?.(ev.candidate.candidate);
    };
    pc.oniceconnectionstatechange = () => {
      const s = pc.iceConnectionState;
      const note = ICE_NOTE.get(s);
      if (note) this.note(note);
    };
  }

  attachDataChannel(dc: RTCDataChannel) {
    this.dc = dc;
    // Binary messages arrive as Blobs by default; we want ArrayBuffers.
    dc.binaryType = "arraybuffer";
    dc.onopen = () => {
      this.opened = true;
      this.note("streaming…");
      this.onOpen?.();
      // Announce tile-delta support: the agent may ship ORT1 tile
      // frames (keyframes stay plain JPEGs). Best effort — an older
      // agent drops the unknown kind and keeps sending full frames.
      this.sendText(JSON.stringify({ kind: "proto", tiles: 1 }));
      // A fresh controller joins mid-stream: the next static-skip
      // keyframe is up to 2 s away — ask for one now.
      window.setTimeout(() => {
        if (!this.stopped && this.frames === 0) this.requestKeyframe();
      }, 600);
    };
    dc.onclose = () => {
      if (!this.stopped && this.transport === "p2p") this.note("data channel closed");
    };
    dc.onmessage = (ev) => this.onMediaChunk(ev.data);
  }

  // attachVideoChannel binds the lossy frame channel; messages share the
  // media path (binary frames + text cursor updates).
  attachVideoChannel(dc: RTCDataChannel) {
    dc.onmessage = (ev) => this.onMediaChunk(ev.data);
  }

  /** Send one input event: or1 text frame (p2p) or relay envelope (ADR-010).
   * A monotonic send timestamp rides along; the host echoes it in the next
   * cursor envelope so the HUD can show the input round trip. */
  sendInput(ev: Record<string, unknown>): boolean {
    return this.sendText(JSON.stringify({ ...ev, ts: Math.round(performance.now()) }));
  }

  /** HUD snapshot: totals plus rolling fps/bandwidth over the poll gap. */
  stats(): {
    frames: number;
    bytes: number;
    fps: number;
    kbps: number;
    rtt: number | null;
    rttMed: number | null;
    transport: string;
    perf: {
      cap: number;
      enc: number;
      i2f: number;
      fps: number;
      drop: number;
      il?: string;
    } | null;
  } {
    const now = performance.now();
    if (this.pollAt > 0) {
      const dt = (now - this.pollAt) / 1000;
      if (dt > 0.2) {
        this.fps = (this.frames - this.pollFrames) / dt;
        this.kbps = (this.bytes - this.pollBytes) / 1024 / dt;
        this.pollFrames = this.frames;
        this.pollBytes = this.bytes;
        this.pollAt = now;
      }
    } else {
      this.pollFrames = this.frames;
      this.pollBytes = this.bytes;
      this.pollAt = now;
    }
    const rtt = this.rttHist.length ? this.rttHist[this.rttHist.length - 1] : null;
    const med = this.rttHist.length
      ? [...this.rttHist].sort((a, b) => a - b)[Math.floor(this.rttHist.length / 2)]
      : null;
    return {
      frames: this.frames,
      bytes: this.bytes,
      fps: this.fps,
      kbps: this.kbps,
      rtt,
      rttMed: med,
      transport: this.transport,
      perf: this.perf,
    };
  }

  private sendText(text: string): boolean {
    if (this.transport === "relay") {
      this.sig.relay(this.peerID, text);
      return true;
    }
    const dc = this.dc;
    if (!dc || dc.readyState !== "open") return false;
    dc.send(text);
    return true;
  }

  /**
   * Keyframe on demand: after a stream resync the next forced keyframe
   * is up to the 2 s static-skip interval away — ask the host to ship
   * one now instead of staring at a torn frame. Throttled so congestion
   * loss cannot turn this into a keyframe storm. resyncs rides along so
   * the host can tell loss bursts apart from join/desync requests and
   * temporarily shorten its keyframe interval (keyframe rate on loss).
   */
  private requestKeyframe() {
    const now = Date.now();
    if (now - this.lastKeyframeReq < 1500) return;
    this.lastKeyframeReq = now;
    this.sendText(JSON.stringify({ kind: "keyframe", resyncs: this.reasm.resyncs }));
  }

  /**
   * Fall back to the hub relay (ADR-010): tear the peer connection down
   * (ICE cannot connect — VPN/NAT topology) and mark the session so the
   * next offer is sent with transport:"relay". Files/term/audio need
   * their own channels and stay p2p-only; view + input keep working.
   */
  switchToRelay() {
    if (this.stopped || this.transport === "relay") return;
    this.transport = "relay";
    this.pendingIce = [];
    this.dc = null;
    try {
      void this.pc.close();
    } catch {
      /* already failed */
    }
  }

  // Binary relay media (protocol 2, ADR-010): the hub already stripped
  // the routing header; the chunk goes straight to the frame pipeline —
  // no JSON, no base64.
  onBinaryRelay(data: Uint8Array) {
    if (this.stopped) return;
    this.onMediaChunk(data);
  }

  onEnvelope(e: Envelope) {
    if (this.stopped) return;
    switch (e.type) {
      case "answer": {
        const p = e.payload as {
          sdp: string;
          transport?: string;
          display?: number;
          displays?: DisplayInfo[];
        };
        // Multi-monitor: the answer names the display actually captured
        // and lists the host's monitors (selector data).
        this.displays = p.displays ?? [];
        this.activeDisplay = p.display ?? 0;
        this.onDisplays?.(this.displays, this.activeDisplay);
        if (p.transport === "relay") {
          // Relay offer accepted (ADR-010): frames follow as relay
          // envelopes through the hub; no peer connection involved.
          this.opened = true;
          this.note("streaming via hub relay…");
          this.onOpen?.();
          // Side channels now have a live tunnel: rebind files/term/
          // audio onto the virtual channels (amendment 3).
          this.onRelayReady?.();
          // Announce tile-delta support (matches the p2p onopen path).
          this.sendText(JSON.stringify({ kind: "proto", tiles: 1 }));
          // Same join-mid-stream nudge as the p2p open path.
          window.setTimeout(() => {
            if (!this.stopped && this.frames === 0) this.requestKeyframe();
          }, 600);
          break;
        }
        if (this.transport !== "p2p") break; // late answer to a torn-down p2p attempt
        void this.pc
          .setRemoteDescription({ type: "answer", sdp: p.sdp })
          .then(() => {
            this.remoteSet = true;
            // Pending candidates already carry sdpMid: "0" (set on arrival).
            for (const c of this.pendingIce) void this.pc.addIceCandidate(c);
            this.pendingIce = [];
          })
          .catch((err) => this.note(`bad answer: ${String(err)}`));
        break;
      }
      case "relay": {
        const p = e.payload as { text?: string; data?: string };
        if (p.data) {
          const bin = atob(p.data);
          const chunk = new Uint8Array(bin.length);
          for (let i = 0; i < bin.length; i++) chunk[i] = bin.charCodeAt(i);
          this.onMediaChunk(chunk);
        } else if (p.text) {
          this.onMediaChunk(p.text);
        }
        break;
      }
      case "ice": {
        const p = e.payload as { candidate: string };
        // sdpMid is mandatory in Firefox: a candidate with no media-line
        // binding is rejected outright ("Cannot add a candidate without
        // either sdpMid or sdpMLineIndex"), which kills the whole ICE
        // attempt. The datachannel-only SDP has exactly one section, 0.
        const init: RTCIceCandidateInit = { candidate: p.candidate, sdpMid: "0" };
        if (this.transport !== "p2p") break;
        if (this.remoteSet) {
          void this.pc.addIceCandidate(init).catch(() => {});
        } else {
          this.pendingIce.push(init);
        }
        break;
      }
      case "ctrl": {
        const p = e.payload as { event: string; reason?: string; display?: number };
        if (p.event === "session-denied") {
          this.note(`session denied: ${p.reason ?? "unknown"}`);
        }
        if (p.event === "session-ended") {
          this.note(`host ended the session (${p.reason ?? "unknown"})`);
          this.onEnded?.(p.reason ?? "");
        }
        if (p.event === "display") {
          if (p.reason) {
            // Switch denied (stale selector, hot-unplugged): revert to
            // the host's authoritative display.
            this.onDisplay?.(this.activeDisplay, p.reason);
          } else {
            this.activeDisplay = p.display ?? this.activeDisplay;
            this.onDisplay?.(this.activeDisplay, "");
          }
        }
        break;
      }
      case "error": {
        const p = e.payload as { code: string; message?: string };
        if ((p.message ?? "").includes("controller token")) {
          clearToken();
          this.onAuthNeeded?.();
          break;
        }
        this.note(`signaling error: ${p.code} ${p.message ?? ""}`);
        break;
      }
      default:
    }
  }

  private onMediaChunk(data: unknown) {
    // Cursor overlay and clipboard replies ride along as JSON text messages.
    if (typeof data === "string") {
      try {
        const m = JSON.parse(data) as {
          type?: string;
          x?: number;
          y?: number;
          ts?: number;
          emb?: number;
          text?: string;
          error?: string;
          cap?: number;
          enc?: number;
          i2f?: number;
          fps?: number;
          drop?: number;
          il?: string;
        };
        if (m.type === "cursor" && typeof m.x === "number" && typeof m.y === "number") {
          this.onCursor?.(m.x, m.y, m.emb === 1);
          // The host echoed our newest input timestamp: honest round trip.
          if (typeof m.ts === "number") {
            const rtt = performance.now() - m.ts;
            if (rtt >= 0 && rtt < 10000) {
              this.rttHist.push(Math.round(rtt));
              if (this.rttHist.length > 10) this.rttHist.shift();
            }
          }
        } else if (m.type === "perf") {
          this.perf = {
            cap: m.cap ?? 0,
            enc: m.enc ?? 0,
            i2f: m.i2f ?? 0,
            fps: m.fps ?? 0,
            drop: m.drop ?? 0,
            il: m.il,
          };
        } else if (m.type === "clipboard" && typeof m.text === "string") {
          this.onClipboard?.(m.text);
        } else if (m.type === "clipboard-error") {
          this.onClipboardError?.(m.error ?? "unknown error");
        }
      } catch {
        // ignore malformed cursor messages
      }
      return;
    }
    // p2p delivers ArrayBuffers (binaryType), the relay path feeds
    // decoded Uint8Arrays — both go into the same chunk parser.
    let bytes: Uint8Array;
    if (data instanceof ArrayBuffer) {
      bytes = new Uint8Array(data);
    } else if (data instanceof Uint8Array) {
      bytes = data;
    } else {
      return;
    }
    const frame = this.reasm.feed(bytes);
    if (this.reasm.resyncs !== this.seenResyncs) {
      this.seenResyncs = this.reasm.resyncs;
      // A frame was lost mid-stream: the tile baseline may have holes.
      // Deltas wait until the next full frame re-stamps it.
      this.baseValid = false;
      if (!frame) this.requestKeyframe();
    }
    if (!frame) return;
    this.frames++;
    this.bytes += frame.byteLength;
    this.onStat?.(this.frames, this.bytes);
    if (frame.length > ortHeaderLen && frame[0] === 0x4f && frame[1] === 0x52) {
      // ORT1: tile-delta frame — composite changed tiles onto the
      // persistent baseline canvas, then blit it to the visible one.
      this.applyTileFrame(frame);
      return;
    }
    if (frame[0] !== 0xff || frame[1] !== 0xd8) {
      // Neither JPEG nor ORT1: protocol desync — ask for a full frame.
      this.requestKeyframe();
      return;
    }
    this.frameNo++;
    const blob = new Blob([frame.slice().buffer as ArrayBuffer], { type: "image/jpeg" });
    createImageBitmap(blob)
      .then((bmp) => {
        const cv = this.getCanvas();
        if (!cv) return;
        // Fit the stream into the canvas; the canvas element scales via CSS.
        if (cv.width !== bmp.width || cv.height !== bmp.height) {
          cv.width = bmp.width;
          cv.height = bmp.height;
        }
        const ctx = cv.getContext("2d");
        ctx?.drawImage(bmp, 0, 0);
        // Stamp the tile baseline so later ORT1 frames composite from
        // exactly this content.
        const base = this.baseCanvas;
        const bctx = this.baseCtx;
        if (base.width !== bmp.width || base.height !== bmp.height) {
          base.width = bmp.width;
          base.height = bmp.height;
        }
        bctx?.drawImage(bmp, 0, 0);
        this.baseValid = true;
        bmp.close();
      })
      .catch((err) => this.note(`frame decode failed: ${String(err)}`));
  }

  /** Apply one ORT1 tile-delta frame (agent/capture tiles.go): the
   * header carries the frame dims and the changed 32px tile list, the
   * rest is concatenated per-tile JPEGs. Tiles draw into the baseline
   * canvas; when every tile of this frame landed, the baseline blits
   * to the visible canvas. If no baseline exists yet (joined mid-delta
   * stream), a keyframe request fixes the stream. */
  private applyTileFrame(frame: Uint8Array) {
    const view = new DataView(frame.buffer, frame.byteOffset, frame.byteLength);
    const w = view.getUint16(4, true);
    const h = view.getUint16(6, true);
    const n = view.getUint16(9, true);
    const base = this.baseCanvas;
    if (!this.baseValid || base.width !== w || base.height !== h || !this.baseCtx) {
      this.requestKeyframe(); // no proven baseline to composite onto
      return;
    }
    this.frameNo++;
    const no = this.frameNo;
    const ctx = this.baseCtx;
    const start = ortHeaderLen + n * 6;
    const jobs: Promise<void>[] = [];
    let off = start;
    for (let i = 0; i < n; i++) {
      const ent = 11 + i * 6;
      const tx = view.getUint16(ent, true);
      const ty = view.getUint16(ent + 2, true);
      const len = view.getUint16(ent + 4, true);
      const tile = frame.subarray(off, off + len);
      off += len;
      // The Blob part needs a plain ArrayBuffer view (TS lib types).
      const part = tile.slice().buffer as ArrayBuffer;
      jobs.push(
        createImageBitmap(new Blob([part], { type: "image/jpeg" }))
          .then((bmp) => {
            // A full frame that arrived meanwhile re-baselines the
            // canvas: stale tile draws and blits must not pollute it.
            if (no === this.frameNo) ctx.drawImage(bmp, tx * 32, ty * 32);
            bmp.close();
          }),
      );
    }
    Promise.all(jobs)
      .then(() => {
        if (no !== this.frameNo || this.stopped) return;
        const cv = this.getCanvas();
        if (!cv) return;
        if (cv.width !== w || cv.height !== h) {
          cv.width = w;
          cv.height = h;
        }
        cv.getContext("2d")?.drawImage(base, 0, 0);
      })
      .catch(() => this.requestKeyframe()); // a tile failed to decode
  }

  stop() {
    if (this.stopped) return;
    this.stopped = true;
    try {
      this.sig.bye(this.peerID);
    } catch {
      /* connection may already be gone */
    }
    this.dc?.close();
    void this.pc.close();
    this.sig.close();
  }
}
