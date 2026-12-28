'use strict';
const byId = id => document.getElementById(id);
const form = byId('setup');
const theme = byId('theme');
theme.hidden = false;
theme.onclick = () => {
  const light = document.body.classList.toggle('light');
  theme.setAttribute('aria-label', light ? 'Dark mode' : 'Light mode');
};
const reveal = byId('reveal'), password = byId('password');
reveal.hidden = false;
reveal.onclick = () => {
  const show = password.type === 'password';
  password.type = show ? 'text' : 'password';
  reveal.setAttribute('aria-label', show ? 'Hide password' : 'Show password');
  reveal.querySelector('use').setAttribute('href', show ? '#hide' : '#eye');
};
if (!byId('ssid').required) {
  byId('wired').hidden = false;
  const update = () => {
    const off = !byId('backup').checked;
    byId('network').hidden = byId('ssid').disabled = password.disabled = off;
    byId('ssid').required = !off;
  };
  byId('backup').onchange = update;
  update();
}
const boxes = Array.from(byId('checks').querySelectorAll('input'));
const limited = Number(byId('limited').dataset.mask);
function sharing(detail) {
  const mask = boxes.reduce((m, box, i) => box.checked ? m : m | (1 << i), 0);
  const choice = !mask ? 'Full' : mask === limited ? 'Limited' : 'Custom';
  byId('choice').textContent = choice + (mask & 1 ? ' · no coordinates' : ' · includes location');
  const active = detail ? 'Custom' : choice;
  byId('checks').hidden = active !== 'Custom';
  for (const button of byId('presets').children)
    button.setAttribute('aria-pressed', button.textContent === active);
  byId('description').textContent = !mask ? 'Full includes station location and all available measurements.' :
    mask === limited ? 'Limited excludes position, raw pseudoranges and carrier phase.' :
    mask & 1 ? 'Station coordinates are withheld.' : 'This selection includes station location.';
}
byId('presets').hidden = false;
for (const [id, mask] of [['full', 0], ['limited', limited]])
  byId(id).onclick = () => {
    boxes.forEach((box, i) => box.checked = !(mask & (1 << i)));
    sharing(false);
  };
byId('custom').onclick = () => sharing(true);
byId('checks').onchange = () => sharing(true);
sharing(false);
const host = byId('host'), port = byId('port');
const token = byId('token'), keep = byId('keepwg'), wg = byId('wg');
const address = () => JSON.stringify([host.value, port.value, byId('insecure')?.checked]);
let last = address();
function refresh() {
  if (address() !== last) {
    if (token) token.value = '';
    if (wg) wg.value = '';
    last = address();
  }
  const tunnel = wg && (wg.value.trim() || keep?.checked);
  byId('destination').textContent = host.value + (port.value === '5580' ? '' : ':' + port.value) + (tunnel ? ' · WireGuard' : '');
  if (wg) byId('tunnel').textContent = tunnel ? 'Configured' : 'Off';
  if (byId('sensor')) byId('sensor').textContent =
    byId('hz').value + ' Hz · ' + byId('motion').selectedOptions[0].textContent;
}
form.oninput = refresh;
refresh();
form.addEventListener('invalid', e => {
  const section = e.target.closest('details');
  if (section) section.open = true;
}, true);
window.addEventListener('pageshow', () => {
  byId('save').disabled = false;
  byId('message').textContent = '';
  refresh();
  sharing(false);
});
// Leave the native form in place on older browsers. Keep the fields available
// for a retry after a failed join, without storing them in browser storage.
if (window.fetch && window.URLSearchParams) form.onsubmit = async event => {
  event.preventDefault();
  const save = byId('save'), message = byId('message');
  if (save.disabled) return;
  save.disabled = true;
  message.textContent = byId('ssid').disabled ? 'Saving settings…' :
    'Checking Wi-Fi… Stay on the setup network. Your phone may briefly disconnect.';
  try {
    const body = new URLSearchParams(new FormData(form));
    const response = await fetch(form.action, {method: 'POST', body, mode: 'same-origin'});
    const text = await response.text();
    if (response.ok) {
      const page = new DOMParser().parseFromString(text, 'text/html');
      const title = page.querySelector('h1').textContent;
      const detail = page.querySelector('p').textContent;
      const result = document.createElement('div');
      result.className = 'stack output';
      result.append(document.createElement('h2'), document.createElement('p'));
      result.firstChild.textContent = title;
      result.lastChild.textContent = detail;
      form.replaceWith(result);
      return;
    }
    message.textContent = text || 'Settings could not be saved. Check the form and try again.';
  } catch {
    message.textContent = 'Connection lost. Check the station. If it is still in setup, rejoin its network and try again.';
  }
  save.disabled = false;
  message.scrollIntoView({block: 'nearest'});
};
