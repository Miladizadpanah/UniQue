// Temporary browser probe for the E2E PG workflow: logs in (seeded jar
// cookies or the real UI form), then loads the reported-broken panel pages
// (and Clients as a control) in headless Chrome under the production base
// path, printing whether Vue actually mounted plus every console error /
// page error / failed request, the globals the page apps capture at boot,
// the loaded-resource list (404s and double-loads show up there), and a DOM
// snippet for the blank-page cases. Also repeats the page checks as the
// seeded reseller, and drives the subscription page's tab + copy actions.
// Delete with the E2E workflow once the regression is fixed.
import puppeteer from 'puppeteer-core';
import fs from 'node:fs';

const exe = process.env.CHROME_EXE;
const base = process.env.PROBE_BASE || 'http://127.0.0.1:2083/subs';
const sleep = ms => new Promise(r => setTimeout(r, ms));

const browser = await puppeteer.launch({
  executablePath: exe,
  headless: true,
  args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu'],
});

async function argText(handle) {
  try {
    const s = await handle.evaluate(o => {
      if (o && o.stack) return String(o.stack).slice(0, 600);
      try { return JSON.stringify(o)?.slice(0, 300); } catch (e) { return String(o).slice(0, 300); }
    });
    return s;
  } catch (e) {
    return '?';
  }
}

function watch(page) {
  const state = { logs: [] };
  page.on('console', async m => {
    const t = m.type();
    if (t === 'error' || t === 'warning') {
      const parts = [];
      for (const a of m.args().slice(0, 4)) parts.push(await argText(a));
      state.logs.push(`console.${t}: ${parts.join(' | ')}`);
    }
  });
  page.on('pageerror', e => state.logs.push(`pageerror: ${(e.stack || e.message || '').slice(0, 400)}`));
  page.on('requestfailed', r => state.logs.push(`reqfail: ${r.url()} ${(r.failure() || {}).errorText || ''}`));
  page.on('response', r => { if (r.status() >= 400) state.logs.push(`http${r.status()}: ${r.url()}`); });
  return state;
}

// Collectors installed before any page script runs: window.onerror /
// unhandledrejection with stacks (SyntaxErrors during parse surface here
// even when Runtime.exceptionThrown racing makes puppeteer miss them), and
// a MutationObserver that notes whether #app ever existed and every time an
// element containing it is removed.
async function installCollectors(page) {
  await page.evaluateOnNewDocument(() => {
    window.__errs = [];
    window.addEventListener('error', e => {
      window.__errs.push('ERR ' + e.message + ' @ ' + (e.filename || '') + ':' + e.lineno + ':' + e.colno);
    }, true);
    window.addEventListener('unhandledrejection', e => {
      const r = e.reason;
      window.__errs.push('REJ ' + (r && (r.stack || r.message) || String(r)).slice(0, 300));
    });
    const trace = { appSeen: false, removals: [] };
    window.__apptrace = trace;
    const note = () => { if (document.getElementById('app')) trace.appSeen = true; };
    const obs = new MutationObserver(muts => {
      note();
      for (const m of muts) {
        for (const n of m.removedNodes) {
          if (n.nodeType === 1 && (n.id === 'app' || (n.querySelector && n.querySelector('#app')))) {
            trace.removals.push('removed <' + n.tagName.toLowerCase() + '#' + (n.id || '') + '> children=' + (n.childElementCount ?? '?'));
          }
        }
      }
    });
    const start = () => { try { obs.observe(document.documentElement, { childList: true, subtree: true }); } catch (e) {} };
    if (document.documentElement) start();
    else document.addEventListener('readystatechange', start, { once: true });
    note();
    // Timeline: poll #app presence so a mount-then-vanish (or never-mounted)
    // is distinguishable from a render that replaced it during mount.
    window.__apptimeline = [];
    let lastSig = null;
    const iv = setInterval(() => {
      const el = document.getElementById('app');
      const sig = el ? 'present:' + el.childElementCount + ':vc=' + el.hasAttribute('v-cloak') : 'absent';
      if (sig !== lastSig) {
        window.__apptimeline.push(Math.round(performance.now()) + 'ms ' + sig);
        lastSig = sig;
      }
    }, 40);
    setTimeout(() => clearInterval(iv), 9000);
  }).catch(e => console.log('COLLECTOR-INSTALL-ERR:', e.message));
}

const deepSnap = () => {
  const app = document.querySelector('#app');
  const html = document.documentElement.outerHTML;
  const res = (window.__resCache || (window.__resCache = performance.getEntriesByType('resource').map(r => {
    const u = r.name.split('?')[0];
    return u.slice(u.lastIndexOf('/assets/') + 1) + ' sz=' + r.transferSize + ' enc=' + r.encodedBodySize;
  })));
  return {
    url: location.href,
    appChildren: app ? app.children.length : -1,
    vcloak: app ? app.hasAttribute('v-cloak') : null,
    textLen: document.body.innerText.length,
    text: document.body.innerText.slice(0, 200).replace(/\s+/g, ' '),
    sidebars: document.querySelectorAll('aside, .bo-sidebar').length,
    scripts: document.querySelectorAll('script').length,
    htmlLen: html.length,
    globals: {
      MediaQueryMixin: typeof MediaQueryMixin,
      ClientActionsMixin: typeof ClientActionsMixin,
      themeSwitcher: typeof themeSwitcher,
      persianDatepicker: typeof persianDatepicker,
      SizeFormatter: typeof SizeFormatter,
      HttpUtil: typeof HttpUtil,
      ClipboardManager: typeof ClipboardManager,
      QRious: typeof QRious,
    },
    appTrace: window.__apptrace || null,
    timeline: (window.__apptimeline || []).slice(0, 30),
    shellClass: !!document.querySelector('.bo-shell'),
    afterSprite: (() => { const h = document.body.innerHTML; const i = h.indexOf('</svg>'); return i >= 0 ? h.slice(i, i + 700).replace(/\s+/g, ' ') : '(no svg)'; })(),
    winErrs: (window.__errs || []).slice(0, 12),
    bodyChildren: [...document.body.children].map(c => c.tagName.toLowerCase() + '#' + (c.id || '')).slice(0, 30),
    bodyHead: document.body.innerHTML.slice(0, 1200).replace(/\s+/g, ' '),
    resources: res.slice(-70),
  };
};

async function uiLogin(page, user, pass, label) {
  try {
    await page.goto(base + '/', { waitUntil: 'networkidle2', timeout: 45000 });
  } catch (e) {
    console.log(`${label} LOGIN-GOTO: ${e.message}`);
  }
  try {
    await page.waitForSelector('#lgt-user', { timeout: 15000 });
  } catch (e) {
    const snippet = await page.evaluate(() => document.body.innerText.slice(0, 200).replace(/\s+/g, ' ')).catch(x => '(no body)');
    console.log(`${label} LOGIN-FORM-MISSING ${e.message} url=${page.url()} body=${JSON.stringify(snippet)}`);
    return false;
  }
  await page.type('#lgt-user', user, { delay: 20 });
  await page.type('#lgt-pass', pass, { delay: 20 });
  await page.evaluate(() => {
    const b = [...document.querySelectorAll('button')].find(x => /log\s?in/i.test(x.textContent));
    if (b) b.click();
  });
  await sleep(3000);
  const text = await page.evaluate(() => document.body.innerText.slice(0, 160).replace(/\s+/g, ' ')).catch(() => '(no body)');
  console.log(`${label} AFTER-LOGIN url=${page.url()} text=${JSON.stringify(text)}`);
  return true;
}

async function probePages(page, state, label, paths) {
  for (const p of paths) {
    state.logs = [];
    try {
      await page.goto(base + p, { waitUntil: 'networkidle2', timeout: 45000 });
    } catch (e) {
      state.logs.push('goto: ' + e.message);
    }
    await sleep(3000);
    const st = await page.evaluate(deepSnap).catch(e => ({ error: e.message }));
    console.log(`${label} ${p}: ${JSON.stringify(st)}`);
    state.logs.slice(0, 40).forEach(l => console.log(`  LOG ${label} ${p} ${l}`));
    if (st && st.appChildren === -1) {
      // The app vanished with no console error: suspect a template COMPILE
      // failure (production Vue swallows it and renders an empty comment).
      // Vue.compile().errors is gated off in prod, but a failed compile
      // returns the empty render function — bisect by subtree on render
      // source length to find the offending element.
      const ct = await page.evaluate(async () => {
        const out = {};
        const renderLen = html => {
          try {
            const c = Vue.compile(html, { delimiters: ['[[', ']]'] });
            return (c.render || '').toString().length;
          } catch (e) {
            return 'throw:' + String((e && e.message) || e).slice(0, 160);
          }
        };
        try {
          const txt = await fetch(location.href, { credentials: 'include' }).then(r => r.text());
          const doc = new DOMParser().parseFromString(txt, 'text/html');
          const appEl = doc.querySelector('#app');
          out.found = !!appEl;
          if (appEl) {
            out.len = appEl.outerHTML.length;
            out.fullRenderLen = renderLen(appEl.outerHTML);
            try { out.fullRenderHead = Vue.compile(appEl.outerHTML, { delimiters: ['[[', ']]'] }).render.toString().slice(0, 240); } catch (e) { out.fullRenderHead = 'ERR'; }
            // Bisect: a subtree containing the bad construct compiles to the
            // empty render (tiny source); descend into collapsed subtrees
            // until a leaf whose own markup kills the render is isolated.
            const wrap = inner => '<div id="app">' + inner + '</div>';
            const labelOf = el => el.tagName.toLowerCase() + (el.id ? '#' + el.id : '') + (el.className && typeof el.className === 'string' ? '.' + el.className.trim().split(/\s+/)[0] : '');
            const collapsed = html => { const l = renderLen(html); return typeof l === 'number' && l < 40; };
            const findBad = (el, path) => {
              for (const kid of el.children) {
                if (collapsed(wrap(kid.outerHTML))) {
                  const here = [...path, labelOf(kid)];
                  if (kid.children.length) {
                    const deeper = findBad(kid, here);
                    if (deeper) return deeper;
                  }
                  return { path: here.join(' > '), html: kid.outerHTML.slice(0, 1600), el: kid };
                }
              }
              return null;
            };
            const bad = findBad(appEl, ['div#app']);
            if (bad) { out.badPath = bad.path; out.badHTML = bad.html; }
            else out.note = 'no single subtree collapses: culprit is on #app itself or an interaction';
            // Orphan scan: every v-else / v-else-if in the served DOM must be
            // immediately preceded by an element sibling carrying v-if or
            // v-else-if. Vue's compiler hard-errors otherwise (prod: empty
            // render). Also deep-bisect by token presence in render source.
            if (bad) {
              const root = bad.el;
              const scan = base => {
                const rows = [];
                base.querySelectorAll('*').forEach(el => {
                  const kind = el.hasAttribute('v-else-if') ? 'v-else-if' : (el.hasAttribute('v-else') ? 'v-else' : null);
                  if (!kind) return;
                  const p = el.previousElementSibling;
                  rows.push({
                    kind,
                    tag: el.tagName.toLowerCase(),
                    cls: (el.getAttribute('class') || '').slice(0, 36),
                    prev: p ? p.tagName.toLowerCase() + '.' + (p.getAttribute('class') || '').slice(0, 24) : 'NONE',
                    prevIf: p ? (p.hasAttribute('v-if') || p.hasAttribute('v-else-if')) : false,
                  });
                });
                return rows;
              };
              const all = scan(appEl);
              out.elseTotal = all.length;
              out.orphans = all.filter(r => !r.prevIf);
              const srcOf = html => { try { return Vue.compile(html, { delimiters: ['[[', ']]'] }).render.toString(); } catch (e) { return 'THROW:' + String((e && e.message) || e).slice(0, 120); } };
              const tokOf = el => {
                const c = (el.getAttribute('class') || '').trim().split(/\s+/).filter(Boolean)[0];
                if (c) return c;
                if (el.id) return el.id;
                const t = (el.textContent || '').replace(/\s+/g, ' ').trim().slice(0, 24);
                return t || el.tagName.toLowerCase();
              };
              const badHere = el => {
                const s = srcOf(wrap(el.outerHTML));
                if (s.startsWith('THROW')) return true;
                if (s.length < 40) return true;
                const tk = tokOf(el);
                return tk ? !s.includes(tk) : false;
              };
              const descend = (el, path) => {
                for (const kid of el.children) {
                  if (badHere(kid)) {
                    const here = [...path, labelOf(kid)];
                    if (kid.children.length) { const d = descend(kid, here); if (d) return d; }
                    const p = kid.previousElementSibling;
                    return {
                      path: here.join(' > '),
                      html: kid.outerHTML.slice(0, 1400),
                      prevSib: p ? p.tagName.toLowerCase() + ' attrs=' + [...p.attributes].map(a => a.name).join(',') : 'NONE',
                      attrs: [...kid.attributes].map(a => a.name + '=' + (a.value || '').slice(0, 40)).join(' | '),
                    };
                  }
                }
                return null;
              };
              const deep = descend(root, ['transition']);
              if (deep) { out.deepPath = deep.path; out.deepHTML = deep.html; out.deepPrev = deep.prevSib; out.deepAttrs = deep.attrs; }
              else out.deepNote = 'token bisect found nothing under transition';
            }
          }
        } catch (e) {
          out.fetchErr = String((e && e.stack) || e).slice(0, 300);
        }
        return out;
      }).catch(e => ({ error: e.message }));
      console.log(`COMPILE-TEST ${label} ${p}: ${JSON.stringify(ct)?.slice(0, 4500)}`);
    }
  }
}

// --- Admin pass: seeded jar cookies first, UI login fallback. ---
const page = await browser.newPage();
const st = watch(page);
await installCollectors(page);
try {
  const jar = fs.readFileSync('jarB.txt', 'utf8');
  const cookies = [];
  for (let line of jar.split('\n')) {
    if (line.startsWith('#HttpOnly_')) line = line.slice('#HttpOnly_'.length);
    else if (line.startsWith('#')) continue;
    const f = line.split('\t');
    if (f.length < 7) continue;
    cookies.push({ name: f[5], value: f[6], domain: '127.0.0.1', path: f[2] || '/' });
  }
  console.log('JAR-COOKIES:', cookies.map(c => c.name).join(',') || '(none)');
  if (cookies.length) await page.setCookie(...cookies);
} catch (e) {
  console.log('JAR-COOKIES-ERR:', e.message);
}
await page.goto(base + '/panel/clients', { waitUntil: 'networkidle2', timeout: 45000 }).catch(e => console.log('WARM-GOTO:', e.message));
await sleep(1500);
const hasLoginForm = await page.evaluate(() => !!document.querySelector('#lgt-user')).catch(() => false);
if (hasLoginForm) {
  await uiLogin(page, 'admin', 'admin', 'ADMIN');
  st.logs.forEach(l => console.log(`  LOG ADMIN login ${l}`));
} else {
  console.log('ADMIN session from jar cookies');
}
st.logs = [];
await probePages(page, st, 'ADMIN', ['/panel/inbounds', '/panel/clientTemplates', '/panel/tunnels', '/panel/clients']);

// --- Reseller pass: fresh context, real UI login as the seeded reseller. ---
const ctx = await browser.createBrowserContext();
const rpage = await ctx.newPage();
const rst = watch(rpage);
await installCollectors(rpage);
await uiLogin(rpage, 'reseller1', 'admin', 'RESELLER');
rst.logs.forEach(l => console.log(`  LOG RESELLER login ${l}`));
rst.logs = [];
await probePages(rpage, rst, 'RESELLER', ['/panel/inbounds', '/panel/clientTemplates', '/panel/clients']);

// --- Subscription HTML page: the reported dead-clicks page (works in 2.9.2).
// A browser UA gets the HTML page; snapshot Vue state, click the Configs tab
// and the copy action, and report what changed. ---
try {
  const spage = await (await browser.createBrowserContext()).newPage();
  const sst = watch(spage);
  await installCollectors(spage);
  let subUrl = null;
  for (const u of ['http://127.0.0.1:2097/sub/e2e', 'http://127.0.0.1:2097/subs/e2e']) {
    try {
      const r = await spage.goto(u, { waitUntil: 'networkidle2', timeout: 30000 });
      if (r && r.status() === 200) { subUrl = u; break; }
    } catch (e) { /* try the next path */ }
  }
  console.log('SUBPAGE URL:', subUrl || '(none) final=' + spage.url());
  await sleep(2500);
  const snap = () => spage.evaluate(() => {
    const panes = [...document.querySelectorAll('.sub-pane')].map(p => getComputedStyle(p).display);
    const tabs = [...document.querySelectorAll('.sub-tab')].map(t => t.textContent.trim().replace(/\s+/g, ' ') + ':' + t.classList.contains('active'));
    const c = document.getElementById('qrcode');
    let qr = null;
    try { qr = c ? 'canvas ' + c.width + 'x' + c.height + ' dataLen=' + c.toDataURL().length : 'nocanvas'; } catch (e) { qr = 'err:' + e.message; }
    const app = document.querySelector('#app');
    const res = performance.getEntriesByType('resource').map(r => {
      const u = r.name.split('?')[0];
      return u.slice(u.lastIndexOf('/assets/') + 1) + ' sz=' + r.transferSize;
    });
    return {
      url: location.href,
      appIdExists: !!app,
      appVcloak: app ? app.hasAttribute('v-cloak') : null,
      globals: {
        Vue: typeof Vue, QRious: typeof QRious, themeSwitcher: typeof themeSwitcher,
        LanguageManager: typeof LanguageManager, ClipboardManager: typeof ClipboardManager,
        moment: typeof moment, antd: typeof antd, HttpUtil: typeof HttpUtil, Msg: typeof Msg,
      },
      tabs, panes, qr,
      winErrs: (window.__errs || []).slice(0, 8),
      resources: res.slice(-40),
      bodyText: document.body.innerText.slice(0, 200).replace(/\s+/g, ' '),
    };
  }).catch(e => ({ error: e.message }));
  console.log('SUBPAGE BEFORE:', JSON.stringify(await snap()));
  sst.logs.forEach(l => console.log('  LOG SUBPAGE load ' + l));
  sst.logs = [];
  await spage.evaluate(() => {
    const tabs = [...document.querySelectorAll('.sub-tab')];
    const t = tabs.find(x => /config/i.test(x.textContent)) || tabs[1];
    if (t) t.click();
  }).catch(e => console.log('SUBPAGE CLICK-TAB-ERR:', e.message));
  await sleep(1200);
  console.log('SUBPAGE AFTER-TAB:', JSON.stringify(await snap()));
  sst.logs.forEach(l => console.log('  LOG SUBPAGE tabclick ' + l));
  sst.logs = [];
  await spage.evaluate(() => {
    const b = document.querySelector('.sub-action');
    if (b) b.click();
  }).catch(e => console.log('SUBPAGE CLICK-COPY-ERR:', e.message));
  await sleep(1200);
  console.log('SUBPAGE AFTER-COPY:', JSON.stringify(await snap()));
  sst.logs.forEach(l => console.log('  LOG SUBPAGE copyclick ' + l));
} catch (e) {
  console.log('SUBPAGE PROBE-ERR:', e.message);
}

await browser.close();
console.log('BROWSER-PROBE-DONE');
