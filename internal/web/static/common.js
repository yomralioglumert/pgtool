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

// ---- theme and navigation. This file is loaded first in the body, so both are
// there before the page is painted.
let theme = localStorage.getItem('pgtool.theme') || 'auto';
const darkMode = matchMedia('(prefers-color-scheme: dark)');
const setTheme = () => { document.documentElement.dataset.theme = theme === 'auto' ? (darkMode.matches ? 'dark' : 'light') : theme; };
darkMode.addEventListener('change', setTheme); setTheme();

const icon = (paths, box = 20) => {
  const t = document.createElement('template');
  t.innerHTML = `<svg viewBox="0 0 ${box} ${box}" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${paths}</svg>`;
  return t.content.firstChild;
};
const PAGES = [
  ['Change', [
    ['/', 'Diff & sync', '<path d="M3 7h12l-3-3M17 13H5l3 3"/>'],
    ['migrations.html', 'Migrations', '<circle cx="5" cy="4.5" r="1.8"/><circle cx="5" cy="15.5" r="1.8"/><path d="M5 6.3v7.4M10 4.5h7M10 10h7M10 15.5h7"/>'],
    ['backup.html', 'Backups', '<path d="M3 4h14v4H3zM4.5 8v8.5h11V8M8 11.5h4"/>']]],
  ['Look inside', [
    ['query.html', 'Query', '<path d="m4 5 5 5-5 5M11 15.5h6"/>'],
    ['monitor.html', 'Monitor', '<path d="M2.5 10.5h3.5l2.5-6 3.5 11 2.5-5h3"/>'],
    ['health.html', 'Health', '<path d="M10 2.5 16.5 5v4.5c0 4-2.7 6.8-6.5 8-3.8-1.2-6.5-4-6.5-8V5zM7 10l2.2 2.2L13 8.3"/>']]],
  ['Set up', [
    ['connections.html', 'Connections', '<ellipse cx="10" cy="4.8" rx="6.5" ry="2.3"/><path d="M3.5 4.8v10.4c0 1.3 2.9 2.3 6.5 2.3s6.5-1 6.5-2.3V4.8M3.5 10c0 1.3 2.9 2.3 6.5 2.3s6.5-1 6.5-2.3"/>'],
    ['users.html', 'Users', '<circle cx="7.5" cy="7" r="3"/><path d="M2 16.5c.4-3 2.6-4.7 5.5-4.7s5.1 1.7 5.5 4.7M13 4.3a3 3 0 0 1 0 5.4M15.5 12.3c1.4.8 2.3 2.2 2.5 4.2"/>']]],
];
if (location.pathname !== '/login.html') {
  const rail = el('header', 'rail'), bar = el('div', 'bar1'), brand = el('a', 'brand'), nav = el('nav'), foot = el('div', 'foot'), menu = el('button', 'sm', 'Menu'), pick = el('div', 'theme');
  brand.href = '/'; const logo = el('img'); logo.src = 'icon.svg'; logo.width = logo.height = 26; logo.alt = ''; brand.append(logo, 'pgtool');
  menu.id = 'menu'; menu.setAttribute('aria-expanded', 'false');
  menu.onclick = () => menu.setAttribute('aria-expanded', rail.classList.toggle('open'));
  for (const [group, pages] of PAGES) {
    nav.append(el('p', null, group));
    for (const [href, name, paths] of pages) {
      const a = el('a'); a.href = href; a.append(icon(paths), name);
      if (new URL(a.href).pathname === location.pathname) { a.className = 'on'; a.setAttribute('aria-current', 'page'); }
      if (href === 'query.html') a.classList.add('for-editor');
      if (href === 'users.html') { a.id = 'navUsers'; a.hidden = true; }
      nav.append(a);
    }
  }
  pick.setAttribute('role', 'group'); pick.setAttribute('aria-label', 'Theme');
  for (const [v, t] of [['auto', 'Auto'], ['light', 'Light'], ['dark', 'Dark']]) {
    const b = el('button', null, t); b.dataset.v = v; b.setAttribute('aria-pressed', v === theme);
    b.onclick = () => { theme = v; localStorage.setItem('pgtool.theme', v); setTheme(); [...pick.children].forEach(x => x.setAttribute('aria-pressed', x === b)); };
    pick.append(b);
  }
  bar.append(brand, menu); foot.append(pick); rail.append(bar, nav, foot); document.body.prepend(rail);
}

// account says whether this server has user accounts, and who is signed in.
// Controls marked for-editor or for-admin are hidden from other roles; the
// server checks every request itself.
const account = call('/api/auth/state');
account.then(a => {
  if (!a.user || !document.querySelector('.rail')) return;
  document.body.dataset.role = a.role;
  $('navUsers').hidden = a.role !== 'admin';
  const box = el('div', 'me');
  box.append(el('b', null, a.user), el('small', null, a.role[0].toUpperCase() + a.role.slice(1)), btn('Password', '', changePassword),
    btn('Sign out', '', async () => { await call('/api/auth/logout', {}); location.assign('/login.html'); }));
  document.querySelector('.foot').prepend(box);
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
// argument is the label for an empty input, when empty has a meaning. With a
// prompt nothing is picked for the user when there is more than one connection.
function picker(input, prompt) {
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
    if (prompt && list.length > 1) empty = prompt;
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

// ---- SQL colours
const KW = new Set(('select from where and or not null is in like ilike between exists case when then else end as on using join left right full inner outer cross lateral natural ' +
  'group by order having limit offset fetch first next rows only distinct all union intersect except with recursive insert into values update set delete returning conflict do nothing ' +
  'create alter drop table view materialized index sequence schema type function procedure trigger extension database role if replace temp temporary unique primary key foreign references check constraint default generated always identity ' +
  'add column rename to begin commit rollback savepoint transaction read write explain analyze vacuum refresh truncate grant revoke copy asc desc nulls last over partition window filter true false cast call show reset language returns declare cascade restrict').split(' '));
const TOK = /(--[^\n]*|\/\*[\s\S]*?(?:\*\/|$))|(\$([A-Za-z_]\w*)?\$[\s\S]*?(?:\$\3\$|$)|[eE]?'(?:[^']|'')*(?:'|$))|("(?:[^"]|"")*(?:"|$))|(\b\d[\w.]*)|([A-Za-z_\u0080-\uffff][\w$\u0080-\uffff]*)/g;
// sqlText returns the text with its tokens in spans, never as HTML. Colouring is
// optional; very long scripts stay responsive without it.
function sqlText(t) {
  const f = document.createDocumentFragment(); let at = 0;
  if (t.length < 200000) for (const m of t.matchAll(TOK)) {
    const c = m[1] ? 'c' : m[2] ? 's' : m[5] ? 'n0' : m[6] && KW.has(m[6].toLowerCase()) ? 'k' : '';
    if (!c) continue;
    f.append(t.slice(at, m.index), el('span', c, m[0])); at = m.index + m[0].length;
  }
  f.append(t.slice(at));
  return f;
}
const sqlPre = t => { const p = el('pre'); p.append(sqlText(t)); return p; };

// facts is a row of label and value pairs, empty values are left out.
function facts(...pairs) {
  const d = el('dl', 'facts');
  pairs.filter(p => p[1]).forEach(([k, v]) => { const b = el('div'); b.append(el('dt', null, k), el('dd', null, v)); d.append(b); });
  return d;
}
