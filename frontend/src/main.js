import './style.css';
import { GetStatus, SetPeerIP, SetDirection, SetRole, SetVolume, ApplyParams, Toggle, Verify, MarkGlitch, SetAutoStart, SetVolumeKeys, DiscoverPeers, SetNetwork, PairingCode, SetPairingCode, NewPairingCode } from '../wailsjs/go/main/App';

import { ClipboardSetText } from '../wailsjs/runtime/runtime';

const app = document.querySelector('#app');
app.innerHTML = `
  <div class="panel">
    <header>
      <div class="title">hearken</div>
      <div class="route"><span id="self">Mac</span> ⇄ <span id="peer">Win</span><span class="rolebadge" id="rolebadge"></span><span class="ping" id="ping"></span></div>
    </header>

    <div class="selfip" id="selfip"></div>

    <div class="deps" id="deps" hidden></div>
    <div class="deps" id="reach" hidden></div>

    <div class="seg" id="role" title="Host listens for the peer; Client dials the host. Auto = host on macOS, client elsewhere.">
      <button data-role="">Auto</button>
      <button data-role="host">Host</button>
      <button data-role="client">Client</button>
    </div>

    <div class="network-settings">
      <div class="network-row">
        <label for="network">Network</label>
        <select id="network" disabled>
          <option value="choose" disabled hidden>Choose a network</option>
          <option value="tailscale">Tailscale</option>
          <option value="local">Local network</option>
        </select>
        <label class="chk" id="encrypt-row" hidden><input type="checkbox" id="encrypt"> Encrypt</label>
      </div>
      <div id="host-code" hidden>
        <code id="code"></code>
        <div class="network-row">
          <button class="btn ghost sm" id="copy-code">Copy</button>
          <button class="btn ghost sm" id="new-code">New code</button>
        </div>
      </div>
      <div class="iprow" id="client-code" hidden>
        <label class="lbl" for="pair-input">Pairing code</label>
        <input id="pair-input" type="password" autocomplete="off" spellcheck="false" placeholder="Paste host code"/>
        <button class="btn sm" id="pair-save">Save</button>
      </div>
    </div>

    <div class="iprow">
      <label class="lbl" for="ip">Peer IP</label>
      <input id="ip" type="text" inputmode="decimal" placeholder="100.x.y.z (the other machine)" autocomplete="off" spellcheck="false"/>
      <button class="btn sm" id="scan" title="Find listening hosts on the selected network.">Scan</button>
      <button class="btn sm" id="ipsave">Save</button>
    </div>
    <div class="peers" id="peers" hidden></div>

    <button class="power" id="power"><span class="dot"></span><span id="powtxt">Start</span></button>

    <div class="seg" id="dir" title="Which machine's audio flows. Host = the listener; Client = the dialer.">
      <button data-dir="mac2win">Host→Client</button>
      <button data-dir="win2mac">Client→Host</button>
      <button data-dir="both">Both</button>
    </div>

    <label class="slider vol"><span class="lbl" id="vol-l">Volume</span><input type="range" id="vol" min="0" max="100" step="5"><span class="val" id="vol-v"></span></label>

    <div class="pills">
      <div class="pill" id="p-bh"><i></i><span>BlackHole</span></div>
      <div class="pill" id="p-bo"><i></i><span>Bridge Out</span></div>
      <div class="pill" id="p-hear"><i></i><span>Hear</span></div>
      <div class="pill" id="p-talk"><i></i><span>Talk</span></div>
      <div class="pill wide" id="p-peer"><i></i><span>Peer</span></div>
    </div>

    <div class="section">
      <div class="sec-h">Connection <span class="hint">playout adapts automatically</span></div>
      <label class="slider" title="Chunk size the source captures"><span class="lbl">Capture</span><input type="range" id="cap" min="3" max="30" step="1"><span class="val" id="cap-v"></span></label>
      <label class="slider" title="TCP send socket buffer (advanced)"><span class="lbl">Send buffer</span><input type="range" id="snd" min="4" max="128" step="4"><span class="val" id="snd-v"></span></label>
      <label class="slider" title="How long a leg waits for audio before deciding the link is dead and relaunching. Too low and a leg with no peer connected restarts forever, which loads the audio system."><span class="lbl">Peer timeout</span><input type="range" id="peert" min="2000" max="60000" step="1000"><span class="val" id="peert-v"></span></label>
    </div>

    <div class="actions">
      <button class="btn ghost" id="verify">Verify</button>
      <button class="btn ghost" id="mark">Mark glitch</button>
      <button class="btn" id="apply">Apply ⟳</button>
    </div>

    <label class="chk"><input type="checkbox" id="autostart"> Start bridge automatically on launch</label>
    <label class="chk" id="volkeys-row" hidden title="While streaming, this machine's speakers stay muted and its volume keys change the link volume on the receiving machine. The receiving machine's own keys still control its output."><input type="checkbox" id="volkeys"> While streaming, mute this PC and use its volume keys for the link</label>
    <div class="statusline" id="msg">…</div>
  </div>
`;

const $ = (id) => document.getElementById(id);
const setPill = (el, ok, na) => { el.classList.toggle('ok', !!ok && !na); el.classList.toggle('na', !!na); el.classList.toggle('bad', !ok && !na); };
let actionNote = '';
const msg = (t) => {
  actionNote = t;
  $('msg').textContent = networkIssue || t;
};
const sv = () => { $('snd-v').textContent = $('snd').value + ' KB'; $('cap-v').textContent = $('cap').value + ' ms'; $('peert-v').textContent = ($('peert').value / 1000) + ' s'; };
['snd', 'cap', 'peert'].forEach((id) => $(id).addEventListener('input', sv));

let isWin = false, ipFocused = false, touched = false;
let networkBusy = false, networkIssue = '', migrationShown = false;
const networkControls = ['network', 'encrypt', 'copy-code', 'new-code', 'pair-save'];
function lockNetwork(locked) {
  networkBusy = locked;
  networkControls.forEach((id) => $(id).disabled = locked);
}
async function updateNetwork(action) {
  if (networkBusy) return;
  lockNetwork(true);
  try { msg(await action()); } catch { msg('Could not save network settings.'); }
  finally { lockNetwork(false); }
  await refresh();
}
$('ip').addEventListener('focus', () => ipFocused = true);
$('ip').addEventListener('blur', () => ipFocused = false);
['snd', 'cap', 'peert'].forEach((id) => $(id).addEventListener('input', () => touched = true));

async function refresh() {
  let s; try { s = await GetStatus(); } catch (e) { msg('backend error: ' + e); return; }
  isWin = s.os === 'windows';
  $('self').textContent = s.self; $('peer').textContent = s.peer;
  $('ping').textContent = s.pingMs >= 0 ? ` · ${s.pingMs} ms` : '';
  if (!ipFocused && s.peerIP) $('ip').value = s.peerIP;

  const local = s.networkMode === 'local';
  const selfIP = local ? s.selfLANIP : s.selfTailscaleIP;
  $('selfip').textContent = selfIP ? 'This device: ' + selfIP : '';
  $('ip').placeholder = local ? 'Host LAN address' : 'Host Tailscale IPv4';
  if (!networkBusy) {
    $('network').disabled = false;
    $('network').value = s.networkMode;
    $('encrypt-row').hidden = !local;
    $('encrypt').checked = s.encrypt;
    const pairedHost = local && s.encrypt && s.role === 'host';
    $('host-code').hidden = !pairedHost;
    $('client-code').hidden = !(local && s.encrypt && s.role === 'client');
    $('pair-input').placeholder = s.paired ? 'Code saved' : 'Paste host code';
    $('code').textContent = pairedHost ? await PairingCode() : '';
  }
  networkIssue = s.networkIssue || '';
  if (!migrationShown && s.migrationNote && !networkIssue) {
    actionNote = s.migrationNote;
    migrationShown = true;
  }
  msg(actionNote);

  // deps banner
  if (s.missingDeps && s.missingDeps.length) {
    $('deps').hidden = false;
    $('deps').textContent = '⚠ Missing: ' + s.missingDeps.join(', ') + ' — run the installer for this machine.';
  } else if (s.takeoverIssue) {
    $('deps').hidden = false;
    $('deps').textContent = '⚠ Output takeover incomplete: ' + s.takeoverIssue + '.';
  } else $('deps').hidden = true;

  // power
  $('power').classList.toggle('on', s.active);
  $('powtxt').textContent = s.active ? 'Streaming — click to stop' : 'Start';

  // Reachability. The host is the side that listens, so a stopped host means the
  // peer gets connection-refused with nothing on either screen explaining it.
  const peerLabel = s.peer || 'the peer';
  let reach = '', reachInfo = false;
  const ports = s.direction === 'win2mac' || s.direction === 'clientToHost' ? '45001'
    : s.direction === 'mac2win' || s.direction === 'hostToClient' ? '45000' : '45000 and 45001';
  if (s.networkIssue) {
    // The note line gives the specific reason the connection is unavailable.
  } else if (s.role === 'host' && !s.active) {
    reach = `⚠ Not listening. ${peerLabel} cannot connect until you press Start`
      + (s.autoStart ? '.' : ', and “Start bridge automatically on launch” is off.');
  } else if (s.role === 'host' && !s.peerConnected) {
    reach = `Listening on ${ports}. Waiting for ${peerLabel}.`;
    reachInfo = true;
  } else if (s.role === 'client' && !s.peerConnected && s.peerIP) {
    reach = s.pingMs >= 0
      ? '⚠ Waiting for the audio connection. Check that the bridge is running on the host.'
      : `⚠ Cannot reach ${s.peerIP}. Check the address, Tailscale, and the host's firewall.`;
  }
  $('reach').hidden = !reach;
  $('reach').textContent = reach;
  $('reach').classList.toggle('info', reachInfo);

  setPill($('p-bh'), s.blackHole, isWin);
  setPill($('p-bo'), s.bridgeOut, isWin);
  setPill($('p-hear'), s.hearUp);
  setPill($('p-talk'), s.talkUp);
  setPill($('p-peer'), s.peerConnected);
  $('p-peer').querySelector('span').textContent = s.peerConnected ? 'Peer connected' : 'Peer';

  document.querySelectorAll('#dir button').forEach((b) => b.classList.toggle('active', b.dataset.dir === s.direction));
  document.querySelectorAll('#role button').forEach((b) => b.classList.toggle('active', b.dataset.role === (s.roleMode || '')));
  $('rolebadge').textContent = s.role ? ' · ' + s.role : '';

  // Send/Capture and peer timeout are source-side policy.
  const sends = s.role === 'host'
    ? s.direction !== 'win2mac' && s.direction !== 'clientToHost'
    : s.direction !== 'mac2win' && s.direction !== 'hostToClient';
  const sendBufferActive = sends && (!isWin || (local && s.encrypt));
  $('snd').disabled = !sendBufferActive;
  $('cap').disabled = isWin;
  $('peert').disabled = isWin;
  $('snd').closest('.slider').classList.toggle('disabled', !sendBufferActive);
  $('cap').closest('.slider').classList.toggle('disabled', isWin);
  $('peert').closest('.slider').classList.toggle('disabled', isWin);
  $('autostart').checked = !!s.autoStart;
  $('volkeys-row').hidden = !(s.linkRemote && isWin);
  $('volkeys').checked = !!s.volumeKeys;

  if (!touched) { $('snd').value = s.sndBufKB; $('cap').value = s.captureMs; $('peert').value = s.peerTimeoutMs; sv(); }
  // The link volume lives on the receiving host. A sending client shows and sets
  // the host's value, and greys the slider while the host is not answering.
  const volAway = s.linkRemote && !s.linkReachable;
  $('vol-l').textContent = s.linkVolume ? 'Link volume' : 'Volume';
  $('vol').disabled = volAway;
  $('vol').closest('.slider').classList.toggle('disabled', volAway);
  $('vol-v').classList.toggle('elsewhere', volAway);
  if (volAway) $('vol-v').textContent = s.active ? (s.peer || 'peer') + ' not answering' : 'set on ' + (s.peer || 'the peer');
  else if ($('vol') !== document.activeElement) {
    $('vol').value = s.volumePct;
    $('vol-v').textContent = s.linkVolume && s.linkMuted ? 'muted' : s.volumePct + '%';
  }

  // A grayed slider is the OTHER machine's lever — show where to set it instead of a stale value.
  const peerName = s.peer || 'the peer';
  ['cap', 'snd', 'peert'].forEach((id) => {
    const v = $(id + '-v');
    if ($(id).disabled) { v.textContent = id === 'snd' && sends ? 'unavailable in this mode' : 'set on ' + peerName; v.classList.add('elsewhere'); }
    else v.classList.remove('elsewhere');
  });
}

$('network').addEventListener('change', () => updateNetwork(() => SetNetwork($('network').value, $('encrypt').checked)));
$('encrypt').addEventListener('change', () => updateNetwork(() => SetNetwork($('network').value, $('encrypt').checked)));
$('copy-code').addEventListener('click', async () => {
  try { await ClipboardSetText($('code').textContent); msg('Pairing code copied.'); }
  catch { msg('Could not copy the pairing code.'); }
});
$('new-code').addEventListener('click', () => updateNetwork(NewPairingCode));
$('pair-save').addEventListener('click', () => updateNetwork(async () => {
  const result = await SetPairingCode($('pair-input').value);
  if (!result.startsWith('Invalid pairing code')) $('pair-input').value = '';
  return result;
}));
$('pair-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('pair-save').click(); });

$('power').addEventListener('click', async () => { msg('…'); msg(await Toggle()); setTimeout(refresh, 700); });
$('ipsave').addEventListener('click', async () => { msg('saving IP…'); msg(await SetPeerIP($('ip').value)); ipFocused = false; setTimeout(refresh, 700); });
$('ip').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('ipsave').click(); });
$('scan').addEventListener('click', async () => {
  msg('scanning…');
  let peers = [];
  try { peers = await DiscoverPeers(); } catch (e) { msg('scan failed: ' + e); return; }
  const box = $('peers');
  box.innerHTML = '';
  if (!peers || !peers.length) { box.hidden = true; msg('No hearken hosts found. Scan only lists machines that are listening — a client dials out and never appears here.'); return; }
  peers.forEach((p) => {
    const b = document.createElement('button');
    b.className = 'peerchip';
    b.textContent = `${p.name || p.ip} · ${p.os || '?'} · ${p.ip}`;
    b.addEventListener('click', async () => {
      $('ip').value = p.ip;
      msg(await SetPeerIP(p.ip));
      box.hidden = true;
      setTimeout(refresh, 700);
    });
    box.appendChild(b);
  });
  box.hidden = false;
  msg(`Found ${peers.length} hearken host(s) — pick one.`);
});
document.querySelectorAll('#dir button').forEach((b) => b.addEventListener('click', async () => { msg('switching…'); msg(await SetDirection(b.dataset.dir)); setTimeout(refresh, 700); }));
document.querySelectorAll('#role button').forEach((b) => b.addEventListener('click', async () => { msg('switching mode…'); msg(await SetRole(b.dataset.role)); setTimeout(refresh, 700); }));
$('verify').addEventListener('click', async () => { msg('verifying…'); msg(await Verify()); });
$('mark').addEventListener('click', async () => { msg(await MarkGlitch()); });
// The fourth argument is playoutMs. Pass 0 to preserve the saved value.
$('apply').addEventListener('click', async () => { msg('applying…'); const r = await ApplyParams(parseInt($('snd').value), parseInt($('cap').value), 16, 0, parseInt($('peert').value)); touched = false; msg(r); setTimeout(refresh, 800); });
$('autostart').addEventListener('change', async () => { await SetAutoStart($('autostart').checked); });
$('volkeys').addEventListener('change', async () => { msg(await SetVolumeKeys($('volkeys').checked)); });
$('vol').addEventListener('input', () => { $('vol-v').textContent = $('vol').value + '%'; });
$('vol').addEventListener('change', async () => { msg('volume ' + $('vol').value + '%…'); msg(await SetVolume(parseInt($('vol').value))); setTimeout(refresh, 700); });

sv(); refresh(); setInterval(refresh, 2500);
