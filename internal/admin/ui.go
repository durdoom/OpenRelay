package admin

// uiHTML is the single-page admin UI (ADR-008): vanilla JS + fetch, no
// build step. Login form → devices table (fingerprint, mode, rename,
// reset-key) → audit tail. Deliberately minimal: the operator's tool.
const uiHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>OpenRelay admin</title>
<style>
  :root { color-scheme: light dark; }
  body { font: 14px/1.5 system-ui, sans-serif; max-width: 960px; margin: 2rem auto; padding: 0 1rem; }
  h1 { font-size: 1.2rem; } h2 { font-size: 1rem; margin-top: 2rem; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: .35rem .5rem; border-bottom: 1px solid #8884; font-variant-numeric: tabular-nums; }
  input, button, select { font: inherit; padding: .3rem .6rem; }
  code { font-size: .85rem; }
  .online { color: #2a7; } .offline { color: #888; }
  .err { color: #c33; } .ok { color: #2a7; }
  #login { margin-top: 4rem; }
  button.danger { color: #c33; }
</style>
</head>
<body>
<h1>OpenRelay admin</h1>
<div id="login">
  <p>Enter the 6-digit code from your authenticator app.</p>
  <input id="code" inputmode="numeric" autocomplete="one-time-code" maxlength="6" placeholder="123456">
  <button onclick="login()">Sign in</button>
  <p><label><input type="checkbox" id="remember" checked> Remember this browser for 30 days</label></p>
  <p id="msg" class="err"></p>
</div>
<div id="app" hidden>
  <button onclick="logout()" style="float:right">Sign out</button>
  <h2>Devices</h2>
  <table id="devices"><thead>
    <tr><th>Name</th><th>Platform</th><th>Mode</th><th>Online</th><th>Key fingerprint</th>
        <th>First seen</th><th>Last seen</th><th></th></tr>
  </thead><tbody></tbody></table>
  <h2>Audit log</h2>
  <table id="audit"><thead>
    <tr><th>#</th><th>Time</th><th>Actor</th><th>Action</th><th>Details</th></tr>
  </thead><tbody></tbody></table>
  <p><button onclick="load()">Refresh</button> <span id="msg2" class="ok"></span></p>
</div>
<script>
const $ = (id) => document.getElementById(id);
async function api(path, opts) {
  const r = await fetch('/admin/api/' + path, Object.assign({headers: {'Content-Type': 'application/json'}}, opts));
  if (r.status === 401 && path !== 'login') { showLogin(); throw new Error('unauthorized'); }
  if (!r.ok) throw new Error((await r.json()).error || r.status);
  return r.json();
}
function showLogin() { $('login').hidden = false; $('app').hidden = true; }
async function login() {
  try {
    await api('login', {method: 'POST', body: JSON.stringify({code: $('code').value, remember: $('remember').checked})});
    $('code').value = ''; $('msg').textContent = '';
    await boot();
  } catch (e) { $('msg').textContent = e.message; }
}
async function logout() { try { await api('logout', {method: 'POST'}); } catch {} showLogin(); }
async function boot() {
  try { await api('session'); } catch { return showLogin(); }
  $('login').hidden = true; $('app').hidden = false;
  await load();
}
function fmt(ts) { return ts ? new Date(ts * 1000).toLocaleString() : '\u2014'; }
async function load() {
  const devs = await api('devices');
  const tb = $('devices').tBodies[0]; tb.innerHTML = '';
  for (const d of devs) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td></td><td></td><td></td>' +
      '<td class="' + (d.online ? 'online">online' : 'offline">offline') + '</td>' +
      '<td><code>' + (d.key_fingerprint || '\u2014 no key') + '</code></td>' +
      '<td>' + fmt(d.first_seen) + '</td><td>' + fmt(d.last_seen) + '</td><td></td>';
    const tds = tr.children;
    tds[0].textContent = d.name; tds[1].textContent = d.platform || '\u2014';
    const sel = document.createElement('select');
    for (const m of ['assisted', 'managed']) {
      const o = document.createElement('option'); o.value = m; o.textContent = m;
      if (m === d.mode) o.selected = true; sel.append(o);
    }
    sel.onchange = () => patchDevice(d.id, {mode: sel.value});
    tds[2].append(sel);
    const ren = document.createElement('button'); ren.textContent = 'rename';
    ren.onclick = async () => {
      const n = prompt('New name for ' + d.name, d.name);
      if (n) await patchDevice(d.id, {name: n});
    };
    const reset = document.createElement('button'); reset.textContent = 'reset key';
    reset.className = 'danger';
    reset.onclick = async () => {
      if (!confirm('Reset the device key? The device must re-register on next connect.')) return;
      try {
        await api('devices/' + d.id + '/reset-key', {method: 'POST'});
        $('msg2').textContent = 'key reset for ' + d.name; await load();
      } catch (e) { alert(e.message); }
    };
    tds[7].append(ren, ' ', reset);
    tb.append(tr);
  }
  const audit = await api('audit?limit=100');
  const atb = $('audit').tBodies[0]; atb.innerHTML = '';
  for (const e of audit) {
    const tr = document.createElement('tr');
    for (const v of [e.id, fmt(e.ts), e.actor, e.action, e.details]) {
      const td = document.createElement('td'); td.textContent = v; tr.append(td);
    }
    atb.append(tr);
  }
}
async function patchDevice(id, body) {
  try {
    await api('devices/' + id, {method: 'PATCH', body: JSON.stringify(body)});
    $('msg2').textContent = 'saved'; await load();
  } catch (e) { alert(e.message); }
}
boot();
</script>
</body>
</html>`
