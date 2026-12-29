// Temporary browser probe for the E2E PG workflow: logs in (seeded jar
// cookies or the real UI form), then loads the reported-broken panel pages
// (and Clients as a control) in headless Chrome under the production base
// path, printing whether Vue actually mounted plus every console error /
// page error / failed request and a DOM snippet for the blank-page cases.
// Also repeats the page checks as the seeded reseller. Delete with the E2E
// workflow once the regression is fixed.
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

function watch(page) {
  const state = { logs: [] };
  page.on('console', m => {
    const t = m.type();
    if (t === 'error' || t === 'warning') state.logs.push(`console.${t}: ${m.text()}`);
  });
  page.on('pageerror', e => state.logs.push(`pageerror: ${e.message}`));
  page.on('requestfailed', r => state.logs.push(`reqfail: ${r.url()} ${(r.failure() || {}).errorText || ''}`));
  page.on('response', r => { if (r.status() >= 400) state.logs.push(`http${r.status()}: ${r.url()}`); });
  return state;
}

async function uiLogin(page, user, pass, label) {
  try {
    await page.goto(base + '/', { waitUntil: 'networkidle2', timeout: 45000 });
  } catch (e) {
    console.log(`${label} LOGIN-GOTO: ${e.message}`);
  }
  try {
    await page.waitForSelector('#lgt-user', { timeout: 15000 });
  } catch (e) {
    const snippet = await page.evaluate(() =>
      document.body.innerText.slice(0, 200).replace(/\s+/g, ' ')).catch(x => '(no body)');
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
  const text = await page.evaluate(() =>
    document.body.innerText.slice(0, 160).replace(/\s+/g, ' ')).catch(() => '(no body)');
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
    const st = await page.evaluate(() => {
      const app = document.querySelector('#app');
      const html = document.documentElement.outerHTML;
      return {
        url: location.href,
        appChildren: app ? app.children.length : -1,
        vcloak: app ? app.hasAttribute('v-cloak') : null,
        textLen: document.body.innerText.length,
        text: document.body.innerText.slice(0, 200).replace(/\s+/g, ' '),
        sidebars: document.querySelectorAll('aside, .bo-sidebar').length,
        scripts: document.querySelectorAll('script').length,
        htmlLen: html.length,
        htmlHead: html.slice(0, 400),
      };
    }).catch(e => ({ error: e.message }));
    console.log(`${label} ${p}: ${JSON.stringify(st)}`);
    state.logs.slice(0, 40).forEach(l => console.log(`  LOG ${label} ${p} ${l}`));
  }
}

// --- Admin pass: seeded jar cookies first, UI login fallback. ---
const page = await browser.newPage();
const st = watch(page);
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
await uiLogin(rpage, 'reseller1', 'admin', 'RESELLER');
rst.logs.forEach(l => console.log(`  LOG RESELLER login ${l}`));
rst.logs = [];
await probePages(rpage, rst, 'RESELLER', ['/panel/inbounds', '/panel/clientTemplates', '/panel/clients']);

await browser.close();
console.log('BROWSER-PROBE-DONE');
