// Helpers shared by all pages.
const $ = id => document.getElementById(id);
const el = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e; };
const btn = (text, cls, fn) => { const b = el('button', 'sm ' + (cls || ''), text); b.addEventListener('click', fn); return b; };

async function call(url, body, signal) {
  const r = await fetch(url, body && { signal, method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  if (r.status === 401 && url !== '/api/auth/login') { location.assign('/login.html'); throw new Error('Signed out'); }
  const text = await r.text();
  let j; try { j = JSON.parse(text); } catch { throw new Error(text || r.statusText); }
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j;
}
function showErr(e) { $('err').hidden = !e; $('err').textContent = e ? e.message : ''; }

// dialog opens a form; it stays open and shows the error when send fails.
function dialog(id, send) {
  const d = $(id), form = d.querySelector('form'), err = d.querySelector('.err'), ok = form.querySelector('.actions button:last-child');
  err.hidden = true; ok.disabled = false;
  form.onsubmit = async e => {
    e.preventDefault(); ok.disabled = true; err.hidden = true;
    try { await send(); d.close(); refresh(); } catch (x) { err.textContent = x.message; err.hidden = false; }
    ok.disabled = false;
  };
  d.querySelector('.cancel').onclick = () => d.close();
  d.showModal();
}

// account says whether this server has user accounts, and who is signed in.
// Controls marked for-editor or for-admin are hidden from other roles; the
// server checks every request itself.
const account = call('/api/auth/state');
account.then(a => {
  if (!a.user || !document.querySelector('header')) return;
  document.body.dataset.role = a.role;
  if (a.role === 'admin') {
    const l = el('a', location.pathname === '/users.html' ? 'on' : null, 'Users'); l.href = 'users.html';
    document.querySelector('nav').append(l);
  }
  const box = el('div', 'me'), out = btn('Sign out', '', async () => { await call('/api/auth/logout', {}); location.assign('/login.html'); });
  box.append(el('span', null, a.user), btn('Password', '', changePassword), out);
  document.querySelector('header').append(box);
}, () => {});

function changePassword() {
  const d = el('dialog'), f = el('form'), err = el('div', 'err f'), acts = el('div', 'actions'), cancel = el('button', null, 'Cancel'), ok = el('button', 'primary', 'Change password');
  f.append(el('h3', null, 'Change your password'));
  const field = (id, label, auto) => { const b = el('div', 'f'), l = el('label', null, label), i = el('input'); l.htmlFor = i.id = id; i.type = 'password'; i.autocomplete = auto; i.required = true; b.append(l, i); f.append(b); return i; };
  const old = field('meOld', 'Current password', 'current-password'), pw = field('meNew', 'New password', 'new-password'), again = field('meAgain', 'New password again', 'new-password');
  err.setAttribute('role', 'alert'); err.hidden = true; cancel.type = 'button'; cancel.onclick = () => d.close();
  acts.append(cancel, ok); f.append(err, acts); d.append(f); document.body.append(d);
  d.addEventListener('close', () => d.remove());
  f.onsubmit = async e => {
    e.preventDefault(); ok.disabled = true; err.hidden = true;
    try {
      if (pw.value !== again.value) throw new Error('The new passwords are not the same.');
      await call('/api/auth/password', { old: old.value, new: pw.value }); d.close();
    } catch (x) { err.textContent = x.message; err.hidden = false; }
    ok.disabled = false;
  };
  d.showModal();
}

const connections = location.pathname === '/login.html' ? Promise.resolve([]) : call('/api/connections').then(r => r.connections, () => []);

// picker puts a list of saved connections over a connection string input. The
// input stays the source of truth and holds "@name" when one is picked. The
// returned function redraws the list after the input was changed by code; its
// argument is the label for an empty input, when empty has a meaning.
function picker(input) {
  const sel = el('select', 'pick'); sel.setAttribute('aria-label', 'Saved connection');
  input.before(sel);
  let empty = '';
  const show = () => {
    const custom = sel.value === 'custom';
    input.hidden = !custom; sel.classList.toggle('on', !custom);
  };
  const draw = async label => {
    if (label !== undefined) empty = label;
    const list = await connections;
    const opt = (v, t) => { const o = el('option', null, t); o.value = v; return o; };
    sel.replaceChildren(...(empty ? [opt('', empty)] : []), ...list.map(c => opt('@' + c.name, c.name)), opt('custom', 'Connection string…'));
    const v = input.value.trim();
    sel.value = v || empty ? v : list.length ? '@' + list[0].name : 'custom';
    if (sel.selectedIndex < 0) sel.value = 'custom'; // a URL, or @name/database
    if (sel.value !== 'custom') input.value = sel.value;
    sel.hidden = !list.length && !empty;
    show();
  };
  sel.addEventListener('change', () => {
    input.value = sel.value === 'custom' ? '' : sel.value;
    show();
    if (sel.value === 'custom') input.focus();
    input.dispatchEvent(new Event('change'));
  });
  draw();
  return draw;
}
