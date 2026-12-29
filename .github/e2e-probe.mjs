// Temporary browser probe for the E2E PG workflow: authenticates (seeded
// jarB cookies first, real UI login as fallback), then loads the three
// reported-broken panel pages (and Clients as a control) in headless Chrome
// under the production base path, printing whether Vue actually mounted plus
// every console error / page error / failed request. Delete with the E2E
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
const page = await browser.newPage();
let logs = [];
page.on('console', m => {
  const t = m.type();
  if (t === 'error' || t === 'warning') logs.push(`console.${t}: ${m.text()}`);
});
page.on('pageerror', e => logs.push(`pageerror: ${e.message}`));
page.on('requestfailed', r => logs.push(`reqfail: ${r.url()} ${(r.failure() || {}).errorText || ''}`));
page.on('response', r => { if (r.status() >= 400) logs.push(`http${r.status()}: ${r.url()}`); });

// 1) curl-jar cookies (HttpOnly lines carry a #HttpOnly_ prefix in the jar).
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

// 2) Real UI login if the form is there (also proves the login page renders).
try {
  await page.goto(base + '/login', { waitUntil: 'networkidle2', timeout: 45000 });
} catch (e) {
  console.log('LOGIN-GOTO:', e.message);
}
console.log('LOGIN-URL:', page.url());
try {
  await page.waitForSelector('#lgt-user', { timeout: 15000 });
  await page.type('#lgt-user', 'admin', { delay: 20 });
  await page.type('#lgt-pass', 'admin', { delay: 20 });
  await page.evaluate(() => {
    const b = [...document.querySelectorAll('button')].find(x => /log\s?in/i.test(x.textContent));
    if (b) b.click();
  });
  await sleep(3000);
  console.log('AFTER-LOGIN:', page.url());
} catch (e) {
  const snippet = await page.evaluate(() =>
    document.body.innerText.slice(0, 200).replace(/\s+/g, ' ')).catch(x => '(no body: ' + x.message + ')');
  console.log('LOGIN-FORM-MISSING:', e.message, '| url:', page.url(), '| body:', JSON.stringify(snippet));
}
logs.forEach(l => console.log(`  LOG login ${l}`));
logs = [];

for (const p of ['/panel/inbounds', '/panel/clientTemplates', '/panel/tunnels', '/panel/clients']) {
  logs = [];
  try {
    await page.goto(base + p, { waitUntil: 'networkidle2', timeout: 45000 });
  } catch (e) {
    logs.push('goto: ' + e.message);
  }
  await sleep(3000);
  const st = await page.evaluate(() => {
    const app = document.querySelector('#app');
    return {
      url: location.href,
      appChildren: app ? app.children.length : -1,
      vcloak: app ? app.hasAttribute('v-cloak') : null,
      textLen: document.body.innerText.length,
      text: document.body.innerText.slice(0, 240).replace(/\s+/g, ' '),
      sidebars: document.querySelectorAll('aside, .bo-sidebar').length,
    };
  }).catch(e => ({ error: e.message }));
  console.log(`BROWSER ${p}: ${JSON.stringify(st)}`);
  logs.slice(0, 40).forEach(l => console.log(`  LOG ${p} ${l}`));
}

await browser.close();
console.log('BROWSER-PROBE-DONE');
