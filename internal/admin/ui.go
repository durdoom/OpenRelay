package admin

// uiHTML is the single-page admin UI (ADR-008): vanilla JS + fetch, no
// build step. Operator-console shell: section rail (devices, audit),
// device groups with live counters, device table with a per-row action
// menu, audit tail with filters. Deliberately dependency-free: the
// operator's tool. NOTE: served as a Go raw string — no backticks are
// allowed anywhere below; JS uses string concatenation, not templates.
const uiHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>OpenRelay admin</title>
<style>
  :root{
    --bg:#0a141d; --rail:#0c1a26; --side:#0f2030; --line:#1c3448;
    --row:#112535; --text:#dce9f5; --mut:#8aa3b8;
    --teal:#2dd4bf; --teal2:#14b8a6; --green:#34d399; --red:#f87171;
  }
  *{margin:0;padding:0;box-sizing:border-box}
  html,body{height:100%}
  body{background:var(--bg);color:var(--text);font:14px/1.45 "Segoe UI",system-ui,sans-serif}
  button,input,select{font:inherit}
  code{font-family:Consolas,monospace;font-size:12.5px;color:var(--mut)}

  /* ---- shell ---- */
  .shell{display:grid;grid-template-columns:64px 248px 1fr;height:100vh}
  .rail{background:var(--rail);border-right:1px solid var(--line);display:flex;flex-direction:column;align-items:center;padding:14px 0;gap:6px}
  .logo{width:38px;height:38px;border-radius:10px;background:linear-gradient(135deg,#2dd4bf,#0ea5e9);display:grid;place-items:center;font-weight:800;color:#04222b;font-size:15px;margin-bottom:16px}
  .nav{width:44px;height:44px;border-radius:10px;display:grid;place-items:center;color:var(--mut);position:relative;border:none;background:none;cursor:pointer}
  .nav svg{width:21px;height:21px;fill:none;stroke:currentColor;stroke-width:1.8;stroke-linecap:round;stroke-linejoin:round}
  .nav:hover{color:var(--text);background:#102939}
  .nav.on{background:#123540;color:var(--teal)}
  .nav.on::before{content:"";position:absolute;left:-10px;top:10px;bottom:10px;width:3px;border-radius:3px;background:var(--teal)}
  .nav.soon{opacity:.35;cursor:default}
  .rail .sp{flex:1}
  .side{background:var(--side);border-right:1px solid var(--line);padding:18px 14px;display:flex;flex-direction:column;gap:6px;min-width:0}
  .cta{background:linear-gradient(180deg,#2dd4bf,#14b8a6);color:#04272b;font-weight:700;border:none;border-radius:9px;padding:11px 12px;font-size:14px;text-align:center;cursor:pointer}
  .cta:hover{filter:brightness(1.07)}
  .grp{padding:9px 10px;border-radius:8px;color:var(--mut);display:flex;justify-content:space-between;align-items:center;border:1px solid transparent;background:none;cursor:pointer;text-align:left;width:100%}
  .grp b{color:var(--text);font-weight:600}
  .grp:hover{background:#12303d}
  .grp.on{background:#14333f;color:var(--teal);border-color:#1e4a56}
  .grp.on b{color:var(--teal)}
  .grp .n{font-size:12px;background:#1a3848;border-radius:20px;padding:1px 9px;color:#9fc2cf}
  .grp.on .n{background:#0d3a40;color:var(--teal)}
  .main{display:flex;flex-direction:column;min-width:0}
  .top{display:flex;align-items:center;gap:12px;padding:13px 20px;border-bottom:1px solid var(--line);background:#0c1c29}
  .top h1{font-size:16px;font-weight:700;white-space:nowrap}
  .top h1 span{color:var(--mut);font-weight:400}
  .q{margin-left:auto;background:#0f2836;border:1px solid var(--line);border-radius:9px;padding:8px 12px;width:280px;color:var(--text);font-size:13px;outline:none}
  .q:focus{border-color:#2a5a6b}
  .btn{border:1px solid var(--line);background:#10293a;border-radius:8px;padding:8px 14px;color:var(--text);font-size:13px;cursor:pointer}
  .btn:hover{background:#153247}
  .btn.out{color:#f3a6a6}
  .foot{margin-top:auto;padding:11px 20px;color:var(--mut);font-size:12.5px;border-top:1px solid var(--line);display:flex;gap:18px;align-items:center}
  .foot b{color:#9fd8d0}
  .foot .r{margin-left:auto}

  /* ---- tables ---- */
  .scroll{overflow:auto;flex:1}
  table{width:100%;border-collapse:collapse}
  thead th{font-size:11px;text-transform:uppercase;letter-spacing:.06em;color:var(--mut);text-align:left;padding:11px 14px;border-bottom:1px solid var(--line);background:#0d1e2b;position:sticky;top:0;z-index:1}
  tbody td{padding:12px 14px;border-bottom:1px solid #14293a;font-size:13.5px;white-space:nowrap}
  tbody tr:hover td{background:var(--row)}
  .empty{color:var(--mut);padding:26px 14px !important;white-space:normal !important}
  .dev{display:flex;align-items:center;gap:11px;font-weight:600}
  .os{width:34px;height:34px;border-radius:9px;display:grid;place-items:center;font-weight:800;font-size:14px;flex:none}
  img.thumb{width:84px;height:48px;object-fit:cover;border-radius:7px;border:1px solid #14293a;flex:none;background:#0a121c}
  .os.w{background:#123a5c;color:#7cc4ff}.os.a{background:#0f3d2e;color:#5fe0a8}
  .os.l{background:#3d340f;color:#ffd66b}.os.m{background:#2e2e36;color:#d6d8e0}
  .os.x{background:#1a3848;color:#9fc2cf}
  .dev small{display:block;font-weight:400;color:var(--mut);font-size:12px}
  .chip{display:inline-flex;align-items:center;gap:6px;border-radius:20px;padding:3px 11px;font-size:12px;font-weight:600}
  .chip i{width:7px;height:7px;border-radius:50%}
  .chip.on{background:#0d2f22;color:var(--green)}.chip.on i{background:var(--green);box-shadow:0 0 8px var(--green)}
  .chip.off{background:#1c2431;color:var(--mut)}.chip.off i{background:#5c6b7c}
  .chip.live{background:#2a2110;color:#f5b53f}.chip.live i{background:#f5b53f;box-shadow:0 0 8px #f5b53f}
  .mode{font-size:12px;border-radius:6px;padding:3px 9px}
  .mode.mg{background:#123243;color:#8fd6ff}.mode.as{background:#332b12;color:#ffd66b}
  .view{background:var(--teal2);color:#03272a;font-weight:700;border:none;border-radius:7px;padding:7px 15px;font-size:13px;cursor:pointer;text-decoration:none;display:inline-block}
  .view:hover{filter:brightness(1.07)}
  .view.off{background:#1a2836;color:var(--mut);cursor:default}
  .more{color:var(--mut);border:1px solid var(--line);background:none;border-radius:7px;padding:6px 11px;font-size:14px;cursor:pointer}
  .more:hover{color:var(--text);background:#153247}

  /* ---- row menu ---- */
  .menuwrap{position:relative;display:inline-block}
  .menu{position:absolute;right:0;top:calc(100% + 6px);background:#12283a;border:1px solid var(--line);border-radius:10px;box-shadow:0 14px 34px rgba(0,0,0,.5);min-width:200px;z-index:5;overflow:hidden}
  .menu button{display:block;width:100%;text-align:left;background:none;border:none;color:var(--text);padding:10px 14px;font-size:13px;cursor:pointer}
  .menu button:hover{background:#17334a}
  .menu button[disabled]{color:#4d647a;cursor:default}
  .menu button.danger{color:var(--red)}
  .menu hr{border:none;border-top:1px solid var(--line)}

  /* ---- audit ---- */
  .bar{display:flex;gap:10px;align-items:center;padding:14px 20px;flex-wrap:wrap}
  .bar label{color:var(--mut);font-size:12.5px}
  .bar input,.bar select{background:#0f2836;border:1px solid var(--line);border-radius:8px;padding:7px 10px;color:var(--text)}
  .act{background:var(--teal2);color:#03272a;font-weight:700;border:none;border-radius:8px;padding:8px 16px;cursor:pointer}

  /* ---- login ---- */
  .gate{display:grid;place-items:center;height:100vh}
  .card{width:380px;background:var(--side);border:1px solid var(--line);border-radius:16px;padding:30px 30px 26px;text-align:center}
  .card .logo{margin:0 auto 14px;width:44px;height:44px;font-size:17px}
  .card h1{font-size:18px}
  .card p{color:var(--mut);font-size:13px;margin:10px 0 18px}
  .card input[type=text]{width:100%;background:#0f2836;border:1px solid var(--line);border-radius:9px;padding:12px;font-size:20px;letter-spacing:.35em;text-align:center;color:var(--text);outline:none}
  .card input[type=text]:focus{border-color:var(--teal2)}
  .card input[type=password],.card #su-user{width:100%;background:#0f2836;border:1px solid var(--line);border-radius:9px;padding:11px 13px;font-size:14.5px;letter-spacing:normal;text-align:left;color:var(--text);outline:none;margin-top:8px}
  .card input[type=password]:focus,.card #su-user:focus,.card #su-code:focus{border-color:var(--teal2)}
  .card #user{width:100%;background:#0f2836;border:1px solid var(--line);border-radius:9px;padding:11px 13px;font-size:14.5px;text-align:left;color:var(--text);outline:none}
  .card #pass{width:100%;background:#0f2836;border:1px solid var(--line);border-radius:9px;padding:11px 13px;font-size:14.5px;text-align:left;color:var(--text);outline:none;margin-top:8px}
  .card #code{margin-top:8px}
  .surow{margin-top:8px}
  .secret{margin:10px auto 2px;font-family:Consolas,monospace;font-size:12px;color:#9fd8d0;letter-spacing:.12em;word-break:break-all}
  .signin{width:100%;margin-top:14px;background:linear-gradient(180deg,#2dd4bf,#14b8a6);color:#04272b;font-weight:800;border:none;border-radius:9px;padding:12px;font-size:15px;cursor:pointer}
  .card label{display:flex;gap:8px;align-items:center;justify-content:center;color:var(--mut);font-size:13px;margin-top:14px;cursor:pointer}
  .hint{margin-top:18px;padding-top:14px;border-top:1px dashed var(--line);color:#5f7c96;font-size:12px;line-height:1.5}
  .err{color:var(--red);min-height:18px;font-size:13px;margin-top:10px !important}

  /* ---- modal / toast ---- */
  .ov{position:fixed;inset:0;background:rgba(4,10,16,.6);display:grid;place-items:center;z-index:20}
  .dlg{width:640px;background:var(--side);border:1px solid var(--line);border-radius:16px;padding:24px 26px;box-shadow:0 24px 70px rgba(0,0,0,.55);text-align:left}
  .dlg h2{font-size:16px;display:flex;align-items:center}
  .dlg .x{margin-left:auto;background:none;border:none;color:var(--mut);font-size:18px;cursor:pointer}
  .dlg p{color:var(--mut);font-size:13px;margin:12px 0 14px;line-height:1.55}
  .tabs{display:flex;gap:8px;margin-bottom:12px}
  .tab{flex:1;background:#0f2836;border:1px solid var(--line);border-radius:8px;padding:9px 0;color:var(--mut);font-size:13px;font-weight:600;cursor:pointer;text-align:center}
  .tab:hover{color:var(--text)}
  .tab.on{background:#123540;border-color:#1e4a56;color:var(--teal)}
  .optrow{display:flex;gap:10px;align-items:center;margin-bottom:12px}
  .optrow label{display:flex;gap:7px;align-items:center;color:var(--mut);font-size:12.5px;white-space:nowrap}
  .optrow input,.optrow select{background:#0f2836;border:1px solid var(--line);border-radius:8px;padding:7px 10px;color:var(--text);font-size:13px}
  .optrow input{width:180px}
  /* remote deploy: three fields plus the button must stay inside the
     640px dialog — label above input, columns give up width gracefully */
  #remote-row{display:grid;grid-template-columns:minmax(170px,1.2fr) minmax(150px,1fr) minmax(130px,1fr) auto;gap:10px;align-items:end;margin-top:14px;border-top:1px solid var(--line);padding-top:12px;margin-bottom:0}
  #remote-row label{display:flex;flex-direction:column;gap:5px;align-items:stretch}
  #remote-row input{width:100%}
  #remote-row .btn{padding:8px 18px}
  .cmd{background:#0a1c29;border:1px solid var(--line);border-radius:10px;padding:13px 14px;font-family:Consolas,monospace;font-size:12.5px;color:#9fd8d0;white-space:pre-wrap;word-break:break-all;max-height:260px;overflow:auto}
  .dlg .row{display:flex;gap:10px;margin-top:16px;align-items:center}
  .dlg .note{color:#5f7c96;font-size:12px;margin-left:auto;text-align:right;line-height:1.45}
  .toast{position:fixed;right:20px;bottom:20px;background:#123540;border:1px solid #1e4a56;color:var(--text);border-radius:10px;padding:12px 18px;font-size:13.5px;z-index:30;box-shadow:0 10px 30px rgba(0,0,0,.5)}
  .toast.bad{border-color:#5b2a2a;color:#ffb4b4}
  [hidden]{display:none !important}
</style>
</head>
<body>

<!-- gate -->
<div id="login" class="gate">
  <div class="card">
    <div class="logo">OR</div>
    <h1>OpenRelay admin</h1>

    <!-- setup wizard (fresh data dir): create the account, enroll the
         authenticator, confirm with a first code. -->
    <div id="su1" hidden>
      <p>First run here — create the admin account.</p>
      <div class="surow"><input id="su-user" type="text" autocomplete="username" placeholder="admin login" maxlength="32"></div>
      <div class="surow"><input id="su-pass" type="password" autocomplete="new-password" placeholder="password (8+ characters)"></div>
      <div class="surow"><input id="su-pass2" type="password" autocomplete="new-password" placeholder="repeat password"></div>
      <button class="signin" onclick="setupCreate()">Create account</button>
    </div>
    <div id="su2" hidden>
      <p>Scan the QR with your authenticator app, then enter the 6-digit code.</p>
      <img id="su-qr" alt="TOTP enrollment QR" width="192" height="192">
      <div id="su-secret" class="secret"></div>
      <input id="su-code" type="text" inputmode="numeric" autocomplete="one-time-code" maxlength="6" placeholder="&bull;&bull;&bull;&bull;&bull;&bull;">
      <button class="signin" onclick="setupConfirm()">Confirm &amp; sign in</button>
    </div>

    <!-- password gate (an admin account exists) -->
    <div id="pw" hidden>
      <input id="user" type="text" autocomplete="username" placeholder="admin login">
      <input id="pass" type="password" autocomplete="current-password" placeholder="password">
      <input id="code" type="text" inputmode="numeric" autocomplete="one-time-code" maxlength="6" placeholder="&bull;&bull;&bull;&bull;&bull;&bull;">
      <button class="signin" onclick="login()">Sign in</button>
      <label><input type="checkbox" id="remember" checked> Remember this browser for 30 days</label>
    </div>

    <!-- legacy gate (pre-account data dir): code-only -->
    <div id="lg" hidden>
      <p>Enter the 6-digit code from your authenticator app.</p>
      <input id="code-l" type="text" inputmode="numeric" autocomplete="one-time-code" maxlength="6" placeholder="&bull;&bull;&bull;&bull;&bull;&bull;">
      <button class="signin" onclick="loginLegacy()">Sign in</button>
      <label><input type="checkbox" id="remember-l" checked> Remember this browser for 30 days</label>
    </div>

    <p id="msg" class="err"></p>
    <div class="hint" id="hint-setup" hidden>Keep this page private until the setup completes — anyone who reaches it first can create the admin account.</div>
    <div class="hint" id="hint-legacy" hidden>First time here? Run<br><code>openrelay-server -admin-qr</code><br>and scan the enrollment QR with your authenticator.</div>
  </div>
</div>

<!-- app shell -->
<div id="app" class="shell" hidden>
  <div class="rail">
    <div class="logo">OR</div>
    <button class="nav on" id="nav-devices" title="Devices" onclick="section('devices')">
      <svg viewBox="0 0 24 24"><rect x="3" y="4" width="18" height="12" rx="2"/><path d="M8 20h8M12 16v4"/></svg></button>
    <button class="nav" id="nav-sessions" title="Sessions" onclick="section('sessions')">
      <svg viewBox="0 0 24 24"><path d="M4 13a8 8 0 0 1 16 0"/><rect x="2" y="13" width="5" height="7" rx="2"/><rect x="17" y="13" width="5" height="7" rx="2"/></svg></button>
    <button class="nav soon" title="Access — coming soon" disabled>
      <svg viewBox="0 0 24 24"><circle cx="8" cy="15" r="4"/><path d="M11 12 21 3M17 6l3 3"/></svg></button>
    <button class="nav" id="nav-audit" title="Audit" onclick="section('audit')">
      <svg viewBox="0 0 24 24"><path d="M6 3h12v18l-3-2-3 2-3-2-3 2zM9 8h6M9 12h6"/></svg></button>
    <button class="nav soon" title="Settings — coming soon" disabled>
      <svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="3.2"/><path d="M12 2v3M12 19v3M2 12h3M19 12h3M4.9 4.9l2.1 2.1M17 17l2.1 2.1M19.1 4.9 17 7M7 17l-2.1 2.1"/></svg></button>
    <div class="sp"></div>
    <button class="nav" title="Sign out" onclick="logout()">
      <svg viewBox="0 0 24 24"><path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4M16 17l5-5-5-5M21 12H9"/></svg></button>
  </div>

  <div class="side" id="side">
    <button class="cta" onclick="addDevice()">+&nbsp; Add device</button>
    <button class="btn" style="margin-top:8px;width:100%" onclick="installFirewall()">Firewall rule&hellip;</button>
    <div id="groups"></div>
  </div>

  <div class="main">
    <div class="top">
      <h1 id="title">All machines <span></span></h1>
      <input id="q" class="q" placeholder="Search name, platform, fingerprint&hellip;" oninput="renderDevices()">
      <button class="btn" onclick="load()">Refresh</button>
    </div>

    <div class="scroll">
      <!-- devices -->
      <div id="sec-devices">
        <table id="devices"><thead><tr>
          <th>Device</th><th>Status</th><th>Mode</th><th>Key fingerprint</th>
          <th>First seen</th><th>Last seen</th><th style="width:130px"></th>
        </tr></thead><tbody></tbody></table>
      </div>
      <!-- sessions -->
      <div id="sec-sessions" hidden>
        <div class="bar">
          <label>device</label>
          <select id="f-device"><option value="">all</option></select>
          <select id="f-slimit"><option>50</option><option selected>200</option><option>500</option></select>
          <button class="act" onclick="loadSessions()">Apply</button>
          <span id="msg3" style="color:var(--mut);font-size:12.5px"></span>
        </div>
        <table id="sessions"><thead><tr>
          <th>Device</th><th>Controller</th><th>Started</th><th>Duration</th>
          <th>Transport</th><th>Sent</th><th>Input</th><th>Actions</th><th>Files</th><th>Term</th><th>Audio</th>
        </tr></thead><tbody></tbody></table>
      </div>
      <!-- audit -->
      <div id="sec-audit" hidden>
        <div class="bar">
          <label>actor</label> <input id="f-actor" size="12" placeholder="admin">
          <label>action</label> <input id="f-action" size="14" placeholder="device.">
          <select id="f-limit"><option>50</option><option selected>100</option><option>300</option><option>500</option></select>
          <button class="act" onclick="loadAudit()">Apply</button>
          <span id="msg2" style="color:var(--mut);font-size:12.5px"></span>
        </div>
        <table id="audit"><thead><tr>
          <th>#</th><th>Time</th><th>Actor</th><th>Action</th><th>Details</th>
        </tr></thead><tbody></tbody></table>
      </div>
    </div>

    <div class="foot">
      <span id="foot-controllers"></span>
      <span class="r">TOTP-secured &middot; single-owner plane (ADR-008)</span>
    </div>
  </div>
</div>

<!-- add-device modal -->
<div id="modal" class="ov" hidden>
  <div class="dlg">
    <h2>Add a device <button class="x" onclick="closeModal()">&times;</button></h2>
    <p>One-line deploy: the command downloads a version-matched agent from
       this server (<code>/dl</code>), installs it as a system service and
       starts it. The agent registers under its own hostname on first
       connect (TOFU); switch mode or rename later from the device menu.</p>
    <div class="tabs" id="tabs">
      <button class="tab on" data-os="windows" onclick="setOS('windows')">Windows</button>
      <button class="tab" data-os="linux" onclick="setOS('linux')">Linux</button>
      <button class="tab" data-os="macos" onclick="setOS('macos')">macOS</button>
      <button class="tab" data-os="gpo" onclick="setOS('gpo')">GPO / fleet</button>
    </div>
    <div class="optrow">
      <label>arch
        <select id="arch" onchange="renderCmd()">
          <option value="amd64">amd64 (x64)</option>
          <option value="arm64">arm64</option>
        </select>
      </label>
    </div>
    <div class="cmd" id="cmd"></div>
    <div class="row">
      <button class="btn" onclick="copyCmd()">Copy command</button>
      <button class="btn" onclick="closeModal()">Close</button>
      <span class="note">No per-device password (ADR-012): view access is
      the admin TOTP token in the controller browser. Deploying remotely
      needs WinRM on the target (domain machines usually have it); with
      it disabled the hub first enables it via WMI with the entered
      credentials (ADR-014). Credentials are used for this deploy only —
      nothing is stored.</span>
    </div>
    <div class="optrow" id="remote-row">
      <label>remote deploy (WinRM)
        <input id="rd-host" placeholder="host or ip" autocomplete="off" spellcheck="false">
      </label>
      <label>admin user
        <input id="rd-user" placeholder="PC-01\admin" autocomplete="off" spellcheck="false">
      </label>
      <label>password
        <input id="rd-pass" type="password" autocomplete="off">
      </label>
      <button class="btn" id="rd-go" onclick="deployRemote()">Deploy</button>
    </div>
    <div class="row"><span class="note" id="rd-out"></span></div>
  </div>
</div>

<script>
const $ = (id) => document.getElementById(id);
const SECTION_TITLES = { devices: 'All machines ', sessions: 'Session history ', audit: 'Audit log ' };
let cur = 'devices', devs = [], group = 'all';
function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, (ch) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  }[ch]));
}

async function api(path, opts) {
  const r = await fetch('/admin/api/' + path, Object.assign({headers: {'Content-Type': 'application/json'}}, opts));
  if (r.status === 401 && path !== 'login' && !path.startsWith('setup')) { showGate(); throw new Error('unauthorized'); }
  if (!r.ok) throw new Error((await r.json()).error || r.status);
  return r.json();
}
function gate(id) {
  for (const g of ['su1', 'su2', 'pw', 'lg']) $(g).hidden = g !== id;
  $('login').hidden = false; $('app').hidden = true;
}
function showGate() { gate('pw'); }

async function login() {
  try {
    await api('login', {method: 'POST', body: JSON.stringify({username: $('user').value, password: $('pass').value, code: $('code').value, remember: $('remember').checked})});
    $('pass').value = ''; $('code').value = ''; $('msg').textContent = '';
    await boot();
  } catch (e) { $('msg').textContent = e.message; }
}
async function loginLegacy() {
  try {
    await api('login', {method: 'POST', body: JSON.stringify({code: $('code-l').value, remember: $('remember-l').checked})});
    $('code-l').value = ''; $('msg').textContent = '';
    await boot();
  } catch (e) { $('msg').textContent = e.message; }
}

/* ---- first-run setup wizard ---- */
async function setupCreate() {
  try {
    if ($('su-pass').value !== $('su-pass2').value) throw new Error('passwords do not match');
    await api('setup', {method: 'POST', body: JSON.stringify({username: $('su-user').value.trim(), password: $('su-pass').value})});
    await setupQR();
  } catch (e) { $('msg').textContent = e.message; }
}
async function setupQR() {
  try {
    const en = await api('setup/enroll');
    $('su-secret').textContent = en.secret.replace(/(.{4})/g, '$1 ').trim();
    $('su-qr').src = '/admin/api/setup/qr.png?ts=' + Date.now();
    gate('su2');
  } catch (e) { $('msg').textContent = e.message; }
}
async function setupConfirm() {
  try {
    await api('setup/confirm', {method: 'POST', body: JSON.stringify({code: $('su-code').value})});
    $('su-code').value = ''; $('msg').textContent = '';
    await boot();
  } catch (e) { $('msg').textContent = e.message; }
}
async function logout() { try { await api('logout', {method: 'POST'}); } catch (e) {} showGate(); }

async function boot() {
  // Which gate? setup (fresh dir), legacy (code-only data dir), or the
  // password login - unless a valid session already exists (any mode).
  let b = null;
  try { b = await api('bootstrap'); } catch (e) { return gate('pw'); }
  if (!b.authed) {
    if (b.mode === 'setup') {
      // An interrupted enrollment (server restarted mid-wizard) resumes
      // at the QR step.
      let pending = false;
      try { await api('setup/enroll'); pending = true; } catch (e) {}
      if (pending) await setupQR();
      else gate('su1');
      $('hint-setup').hidden = false;
      return;
    }
    if (b.mode === 'legacy') {
      gate('lg');
      $('hint-legacy').hidden = false;
      return;
    }
    gate('pw');
    return;
  }
  $('login').hidden = true; $('app').hidden = false;
  try { var s = await api('session'); } catch (e) { return; }
  $('foot-controllers').innerHTML = s.controllers != null
    ? '<b>' + s.controllers + ' controller(s) connected</b>' : '';
  await load();
}

function section(name) {
  cur = name;
  $('nav-devices').className = 'nav' + (name === 'devices' ? ' on' : '');
  $('nav-sessions').className = 'nav' + (name === 'sessions' ? ' on' : '');
  $('nav-audit').className = 'nav' + (name === 'audit' ? ' on' : '');
  $('side').hidden = name !== 'devices';
  $('app').style.gridTemplateColumns = name === 'devices' ? '64px 248px 1fr' : '64px 1fr';
  $('q').hidden = name !== 'devices';
  $('sec-devices').hidden = name !== 'devices';
  $('sec-sessions').hidden = name !== 'sessions';
  $('sec-audit').hidden = name !== 'audit';
  $('title').innerHTML = SECTION_TITLES[name] + '<span id="cnt"></span>';
  if (name === 'devices') { renderGroups(); renderDevices(); }
  if (name === 'sessions') loadSessions();
  if (name === 'audit') loadAudit();
}

async function load() {
  try {
    devs = await api('devices');
    if (cur === 'devices') { renderGroups(); renderDevices(); }
  } catch (e) { toast(e.message, true); }
  if (cur === 'audit') await loadAudit();
  if (cur === 'sessions') await loadSessions();
}

/* ---- devices ---- */
function osClass(p) {
  p = (p || '').toLowerCase();
  if (p.indexOf('win') === 0) return 'w';
  if (p.indexOf('android') === 0) return 'a';
  if (p.indexOf('linux') === 0) return 'l';
  if (p.indexOf('darwin') === 0 || p.indexOf('mac') === 0) return 'm';
  return 'x';
}
function filtered() {
  const q = $('q').value.trim().toLowerCase();
  return devs.filter((d) => {
    if (group === 'online' && !d.online) return false;
    if (group === 'offline' && d.online) return false;
    if (group === 'managed' && d.mode !== 'managed') return false;
    if (group === 'assisted' && d.mode !== 'assisted') return false;
    if (!q) return true;
    return (d.name + ' ' + (d.platform || '') + ' ' + (d.key_fingerprint || '')).toLowerCase().indexOf(q) >= 0;
  });
}
function renderGroups() {
  const g = { all: devs.length, online: 0, managed: 0, assisted: 0, offline: 0 };
  for (const d of devs) {
    if (d.online) g.online++; else g.offline++;
    if (d.mode === 'managed') g.managed++; else g.assisted++;
  }
  const names = { all: 'All machines', online: 'Online', managed: 'Managed', assisted: 'Assisted', offline: 'Offline' };
  const host = $('groups'); host.innerHTML = '';
  for (const k of ['all', 'online', 'managed', 'assisted', 'offline']) {
    const b = document.createElement('button');
    b.className = 'grp' + (group === k ? ' on' : '');
    b.innerHTML = '<b>' + names[k] + '</b><span class="n">' + g[k] + '</span>';
    b.onclick = () => { group = k; renderGroups(); renderDevices(); };
    host.append(b);
  }
  const c = $('cnt'); if (c) c.textContent = '\u00b7 ' + devs.length;
}
function fmt(ts) { return ts ? new Date(ts * 1000).toLocaleString() : '\u2014'; }

function renderDevices() {
  const tb = $('devices').tBodies[0]; tb.innerHTML = '';
  const rows = filtered();
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td class="empty" colspan="7">No devices here yet. Click <b>+ Add device</b>, start the agent on a machine, and it will register on first connect.</td>';
    tb.append(tr); return;
  }
  for (const d of rows) {
    const tr = document.createElement('tr');
    tr.dataset.dev = d.id;
    const letter = (d.platform || '?').charAt(0).toUpperCase();
    tr.innerHTML =
      '<td><div class="dev">' +
      '<img class="thumb" alt="" hidden>' +
      '<div class="os ' + osClass(d.platform) + '">' + letter + '</div>' +
      '<div>' + esc(d.name) + '<small>' + esc(d.platform || '\u2014') + '</small></div></div></td>' +
      '<td>' + (d.online ? '<span class="chip on"><i></i>Online</span>' : '<span class="chip off"><i></i>Offline</span>') +
      (d.session ? ' <span class="chip live" title="View session started ' + esc(new Date(d.session.started).toLocaleString()) + '"><i></i>live \u00b7 ' + esc(d.session.transport) + '</span>' : '') +
      '</td>' +
      '<td><span class="mode ' + (d.mode === 'managed' ? 'mg">managed' : 'as">assisted') + '</span></td>' +
      '<td><code>' + esc(d.key_fingerprint || '\u2014 no key') + '</code></td>' +
      '<td>' + fmt(d.first_seen) + '</td><td>' + fmt(d.last_seen) + '</td><td></td>';
    const td = tr.children[6];

    const link = document.createElement('a');
    link.className = 'view' + (d.online ? '' : ' off');
    // Deep-link into the controller app (ADR-015): the browser carries
    // the admin session cookie, so the view token is minted silently
    // and the session starts without a second TOTP entry.
    link.href = '/?device=' + encodeURIComponent(d.id);
    link.textContent = '\u25b6 View';
    link.title = d.online ? 'Open the controller console' : 'Device is offline';
    link.onclick = (e) => { if (!d.online) e.preventDefault(); };
    td.append(link);

    const wrap = document.createElement('div'); wrap.className = 'menuwrap';
    const more = document.createElement('button'); more.className = 'more'; more.textContent = '\u22ef';
    const menu = document.createElement('div'); menu.className = 'menu'; menu.hidden = true;
    more.onclick = (e) => { e.stopPropagation(); closeMenus(); menu.hidden = false; };
    menu.append(
      item('Rename\u2026', false, async () => {
        const n = prompt('New name for ' + d.name, d.name);
        if (n) await patchDevice(d.id, {name: n});
      }),
      item('Switch to ' + (d.mode === 'managed' ? 'assisted' : 'managed'), false, async () => {
        await patchDevice(d.id, {mode: d.mode === 'managed' ? 'assisted' : 'managed'});
      }),
      item((d.previews ? 'Hide previews' : 'Show previews'), !d.online && !d.previews, async () => {
        await patchDevice(d.id, {previews: !d.previews});
      }, false, d.previews ? 'stop polling screenshots for this device' : 'poll small screenshots while the list is open'),
      item('Reset key\u2026', false, async () => {
        if (!confirm('Reset the device key? The device must re-register on next connect.')) return;
        try { await api('devices/' + d.id + '/reset-key', {method: 'POST'}); toast('key reset for ' + d.name); load(); }
        catch (e) { toast(e.message, true); }
      }),
      item('Wake (WoL)', d.online || !d.wol_mac, async () => {
        try {
          const r = await api('devices/' + d.id + '/wake', {method: 'POST'});
          toast('wake packet sent to ' + d.name + ' (' + r.mac + ', ' + r.packets + ' frames)');
        } catch (e) { toast(e.message, true); }
      }, false, d.online ? 'device is online' : 'no wake mac recorded yet'),
      item('End session', !d.session, async () => {
        if (!confirm('End the ' + d.session.transport + ' session on ' + d.name + '? The viewer is disconnected; the agent stays online.')) return;
        try { await api('devices/' + d.id + '/kick-session', {method: 'POST'}); toast('session ended on ' + d.name); load(); }
        catch (e) { toast(e.message, true); }
      }, false, 'no active session'),
      item('Kick', !d.online, async () => {
        if (!confirm('Drop the live connection of ' + d.name + '? It will reconnect.')) return;
        try { await api('devices/' + d.id + '/kick', {method: 'POST'}); toast('kicked ' + d.name); load(); }
        catch (e) { toast(e.message, true); }
      }),
      sep(),
      item('Delete\u2026', false, async () => {
        if (!confirm('Delete ' + d.name + ' entirely? Trust is revoked; the device must re-register from scratch.')) return;
        try { await api('devices/' + d.id, {method: 'DELETE'}); toast('deleted ' + d.name); load(); }
        catch (e) { toast(e.message, true); }
      }, true)
    );
    wrap.append(more, menu); td.append(' ', wrap);
    tb.append(tr);
  }
}
function item(label, disabled, fn, danger, why) {
  const b = document.createElement('button');
  b.textContent = label; if (danger) b.className = 'danger';
  if (disabled) { b.disabled = true; b.title = why || 'device is offline'; }
  else b.onclick = () => { closeMenus(); fn(); };
  return b;
}
function sep() { const h = document.createElement('hr'); return h; }
function closeMenus() { for (const m of document.querySelectorAll('.menu')) m.hidden = true; }
document.addEventListener('click', closeMenus);
document.addEventListener('keydown', (e) => { if (e.key === 'Escape') { closeMenus(); closeModal(); } });

async function patchDevice(id, body) {
  try {
    await api('devices/' + id, {method: 'PATCH', body: JSON.stringify(body)});
    toast('saved'); load();
  } catch (e) { toast(e.message, true); }
}

/* ---- hub firewall rule ---- */
async function installFirewall() {
  if (!confirm('Install the Windows Firewall inbound rule for the hub port (netsh)? The server must run elevated for this to succeed.')) return;
  try {
    const r = await api('firewall', {method: 'POST'});
    toast('firewall rule installed (TCP ' + r.port + ')');
  } catch (e) { toast(e.message, true); }
}

/* ---- sessions ---- */
function deviceName(id) {
  for (const d of devs) if (d.id === id) return d.name;
  return id.slice(0, 8) + '\u2026';
}
function fmtBytes(n) {
  if (n < 0) return '\u2014';
  if (n > 1 << 20) return (n / (1 << 20)).toFixed(1) + ' MB';
  if (n > 1 << 10) return (n / (1 << 10)).toFixed(0) + ' KB';
  return n + ' B';
}
function fmtDur(ms) {
  const s = Math.round(ms / 1000);
  if (s < 60) return s + ' s';
  const m = Math.floor(s / 60);
  if (m < 60) return m + ' min ' + (s % 60) + ' s';
  return Math.floor(m / 60) + ' h ' + (m % 60) + ' min';
}
async function loadSessions() {
  const q = new URLSearchParams();
  if ($('f-device').value) q.set('device', $('f-device').value);
  q.set('limit', $('f-slimit').value);
  let rows;
  try { rows = await api('sessions?' + q.toString()); }
  catch (e) { if (e.message !== 'unauthorized') toast(e.message, true); return; }
  // Keep the device filter populated with every known device.
  const sel = $('f-device');
  const want = sel.value;
  const ids = [...new Set(devs.map((d) => d.id))];
  sel.innerHTML = '<option value="">all</option>' + ids.map((i) => '<option value="' + i + '">' + esc(deviceName(i)) + '</option>').join('');
  sel.value = want;
  const tb = $('sessions').tBodies[0]; tb.innerHTML = '';
  if (!rows.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td class="empty" colspan="11">No finished sessions reported yet. Agents record one row per ended view session (needs the current agent build on the device).</td>';
    tb.append(tr); return;
  }
  for (const r of rows) {
    const tr = document.createElement('tr');
    const cells = [
      deviceName(r.device),
      deviceName(r.controller),
      fmt(r.started_at),
      fmtDur(r.duration_ms),
      r.transport || 'p2p',
      fmtBytes(r.bytes_tx),
      (r.input_events || 0) + ((r.input_bad || 0) ? ' (' + r.input_bad + ' bad)' : ''),
      r.actions || 0, r.transfers || 0, r.terms || 0, r.audios || 0,
    ];
    for (const v of cells) {
      const td = document.createElement('td'); td.textContent = v; tr.append(td);
    }
    tb.append(tr);
  }
  const c = $('cnt'); if (c) c.textContent = '\u00b7 ' + rows.length;
}

/* ---- audit ---- */
async function loadAudit() {
  const q = new URLSearchParams();
  if ($('f-actor').value) q.set('actor', $('f-actor').value);
  if ($('f-action').value) q.set('action', $('f-action').value);
  q.set('limit', $('f-limit').value);
  let audit;
  try { audit = await api('audit?' + q.toString()); }
  catch (e) { if (e.message !== 'unauthorized') toast(e.message, true); return; }
  const atb = $('audit').tBodies[0]; atb.innerHTML = '';
  if (!audit.length) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td class="empty" colspan="5">No audit entries match the filter.</td>';
    atb.append(tr); return;
  }
  for (const e of audit) {
    const tr = document.createElement('tr');
    for (const v of [e.id, fmt(e.ts), e.actor, e.action, e.details]) {
      const td = document.createElement('td'); td.textContent = v; tr.append(td);
    }
    atb.append(tr);
  }
  $('msg2').textContent = audit.length + ' entries';
}

/* ---- add-device modal (Wazuh-style one-line deploy) ---- */
let deployOS = 'windows';
function setOS(name) {
  deployOS = name;
  for (const t of document.querySelectorAll('#tabs .tab'))
    t.className = 'tab' + (t.getAttribute('data-os') === name ? ' on' : '');
  renderCmd();
}
function renderCmd() {
  const ws = (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws';
  const base = location.protocol + '//' + location.host;
  const arch = $('arch').value;
  const exe = deployOS === 'windows';
  const goos = deployOS === 'macos' ? 'darwin' : deployOS;
  const file = 'openrelay-agent-' + goos + '-' + arch + (exe ? '.exe' : '');
  const url = base + '/dl/' + file;
  let cmd;
  if (deployOS === 'gpo') {
    // Fleet path: one idempotent installer served by this hub. Works as a
    // GPO startup script (runs at every boot, no-ops once installed), via
    // WinRM, or locally. See docs/DEPLOY.md.
    cmd = 'powershell -NoProfile -ExecutionPolicy Bypass -c "iex (iwr \'' + base + '/install.ps1\' -UseBasicParsing).Content"\n' +
      '\nGPO: Computer Configuration > Windows Settings > Scripts (Startup) >\n' +
      '  PowerShell tab > add this script (browse to ' + base + '/install.ps1\n' +
      '  copied to the netlogon share or any reachable path).\n' +
      'The script is idempotent - re-running at every boot is a no-op once\n' +
      'the OpenRelayAgent service exists. Agents self-update (ADR-011).\n' +
      'Uninstall: download ' + base + '/install.ps1 and run it with -Uninstall.';
  } else if (deployOS === 'windows') {
    cmd = '$dir = "$env:ProgramData\\OpenRelay"\n' +
      'New-Item -ItemType Directory -Force $dir | Out-Null\n' +
      'Invoke-WebRequest -UseBasicParsing "' + url + '" -OutFile "$dir\\openrelay-agent.exe"\n' +
      'New-Service -Name OpenRelayAgent -DisplayName "OpenRelay Agent" -StartupType Automatic ' +
        '-BinaryPathName "$dir\\openrelay-agent.exe -server ' + ws + ' -state $dir\\state -mode managed"\n' +
      'New-NetFirewallRule -DisplayName "OpenRelay Agent" -Direction Inbound -Program "$dir\\openrelay-agent.exe" -Action Allow | Out-Null\n' +
      'sc.exe failure OpenRelayAgent reset= 86400 actions= restart/5000/restart/5000/restart/5000\n' +
      'Start-Service OpenRelayAgent';
  } else if (deployOS === 'linux') {
    cmd = 'sudo mkdir -p /opt/openrelay\n' +
      'sudo curl -fsSL ' + url + ' -o /opt/openrelay/openrelay-agent && sudo chmod +x /opt/openrelay/openrelay-agent\n' +
      "sudo tee /etc/systemd/system/openrelay-agent.service >/dev/null <<'EOF'\n" +
      '[Unit]\nDescription=OpenRelay agent\nAfter=network-online.target\n\n[Service]\n' +
      'ExecStart=/opt/openrelay/openrelay-agent -server ' + ws + ' -state /opt/openrelay/state -mode managed\n' +
      'Restart=always\nRestartSec=3\n\n[Install]\nWantedBy=multi-user.target\nEOF\n' +
      'sudo systemctl daemon-reload && sudo systemctl enable --now openrelay-agent';
  } else {
    cmd = 'sudo mkdir -p /opt/openrelay /usr/local/bin\n' +
      'sudo curl -fsSL ' + url + ' -o /usr/local/bin/openrelay-agent && sudo chmod +x /usr/local/bin/openrelay-agent\n' +
      "sudo tee /Library/LaunchDaemons/io.openrelay.agent.plist >/dev/null <<'EOF'\n" +
      '<?xml version="1.0" encoding="UTF-8"?>\n' +
      '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n' +
      '<plist version="1.0"><dict>\n' +
      '  <key>Label</key><string>io.openrelay.agent</string>\n' +
      '  <key>ProgramArguments</key><array>\n' +
      '    <string>/usr/local/bin/openrelay-agent</string>\n' +
      '    <string>-server</string><string>' + ws + '</string>\n' +
      '    <string>-state</string><string>/opt/openrelay/state</string>\n' +
      '    <string>-mode</string><string>managed</string>\n' +
      '  </array>\n' +
      '  <key>RunAtLoad</key><true/>\n  <key>KeepAlive</key><true/>\n' +
      '</dict></plist>\nEOF\n' +
      'sudo launchctl bootstrap system /Library/LaunchDaemons/io.openrelay.agent.plist';
  }
  $('cmd').textContent = cmd;
}
function addDevice() {
  renderCmd();
  $('modal').hidden = false;
}
function closeModal() { $('modal').hidden = true; }
function copyCmd() {
  navigator.clipboard.writeText($('cmd').textContent).then(() => toast('command copied'));
}

/* ---- remote deploy (ADR-014) ---- */
async function deployRemote() {
  const out = $('rd-out');
  const go = $('rd-go');
  const host = $('rd-host').value.trim();
  const user = $('rd-user').value.trim();
  const pass = $('rd-pass').value;
  if (!host || !user || !pass) { out.textContent = 'host, user and password are required'; return; }
  go.disabled = true;
  out.textContent = 'deploying to ' + host + ' … (the install downloads from this hub; up to a few minutes)';
  try {
    const res = await api('deploy', {method: 'POST', body: JSON.stringify({host, user, pass})});
    $('rd-pass').value = '';
    const lines = res.steps.map(s => (s.ok ? '+ ' : 'x ') + s.name + (s.detail ? ': ' + s.detail : ''));
    out.textContent = (res.ok ? 'DONE — agent installed on ' : 'FAILED — ') + host + '\n' + lines.join('\n');
    if (res.ok) toast('agent deployed to ' + host);
    else toast('deploy failed', true);
    await loadDevices();
  } catch (e) {
    out.textContent = 'deploy failed: ' + e.message;
    toast('deploy failed', true);
  } finally {
    go.disabled = false;
  }
}

/* ---- toast ---- */
let toastTimer = 0;
function toast(text, bad) {
  let t = $('toast-el');
  if (!t) { t = document.createElement('div'); t.id = 'toast-el'; t.className = 'toast'; document.body.append(t); }
  t.textContent = text; t.className = 'toast' + (bad ? ' bad' : '');
  clearTimeout(toastTimer); toastTimer = setTimeout(() => { t.remove(); }, 3200);
}

/* ---- auto refresh (visible tab only) ---- */
setInterval(() => {
  if ($('app').hidden || document.visibilityState !== 'visible') return;
  load();
}, 15000);

/* ---- device-list preview thumbnails (roadmap) ----
 * Polled only while the devices list is open and the tab is visible;
 * one request per device per tick, skipped for offline devices or
 * those with previews disabled (the toggle lives in the row menu). */
async function refreshPreviews() {
  if ($('app').hidden || cur !== 'devices' || document.visibilityState !== 'visible') return;
  const live = devs.filter((d) => d.online && d.previews);
  for (const d of live) {
    const img = document.querySelector('tr[data-dev="' + d.id + '"] img.thumb');
    if (!img) continue;
    try {
      const r = await fetch('/admin/api/devices/' + d.id + '/preview.jpg?t=' + Date.now(), {cache: 'no-store'});
      if (!r.ok) { img.hidden = true; continue; }
      const blob = await r.blob();
      const url = URL.createObjectURL(blob);
      img.onload = () => { if (img.dataset.url) URL.revokeObjectURL(img.dataset.url); img.dataset.url = url; };
      img.src = url;
      img.hidden = false;
    } catch (e) { img.hidden = true; }
  }
}
setInterval(() => { refreshPreviews().catch(() => {}); }, 5000);

boot();
</script>
</body>
</html>`
