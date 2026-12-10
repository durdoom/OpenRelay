import { useEffect, useState } from "preact/hooks";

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

/**
 * M0 controller: live server status. The View/Control surface (WebRTC video,
 * input, HUD) grows in M1/M2 on this same shell.
 */
export function App() {
  const [stats, setStats] = useState<Stats | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let alive = true;
    const tick = async () => {
      try {
        const res = await fetch("/stats");
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        const body = (await res.json()) as Stats;
        if (alive) {
          setStats(body);
          setError(null);
        }
      } catch (e) {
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

  const uptime = stats
    ? `${Math.floor(stats.uptime_seconds / 60)}m ${stats.uptime_seconds % 60}s`
    : "—";

  return (
    <main class="wrap">
      <h1>OpenRelay</h1>
      <p class="sub">self-hosted remote desktop · server status</p>

      {error && <p class="err">server unreachable: {error}</p>}

      {stats && (
        <dl class="grid">
          <div>
            <dt>version</dt>
            <dd>
              {stats.version} ({stats.go_version})
            </dd>
          </div>
          <div>
            <dt>uptime</dt>
            <dd>{uptime}</dd>
          </div>
          <div>
            <dt>hosts online</dt>
            <dd>{stats.connections.hosts}</dd>
          </div>
          <div>
            <dt>controllers online</dt>
            <dd>{stats.connections.controllers}</dd>
          </div>
          <div>
            <dt>messages relayed</dt>
            <dd>{stats.messages.relayed_total}</dd>
          </div>
        </dl>
      )}

      <footer>M0 — foundation. View lands in M1, control in M2.</footer>
    </main>
  );
}
