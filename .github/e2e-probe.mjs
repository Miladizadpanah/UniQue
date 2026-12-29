// Temporary browser probe for the E2E PG workflow: loads the three
// reported-broken panel pages (and Clients as a control) in headless Chrome
// under the production base path, and prints whether Vue actually mounted,
// plus every console error / page error / failed request. Delete with the
// E2E workflow once the regression is fixed.
import puppeteer from 'puppeteer-core';
import fs from 'node:fs';

const exe = process.env.CHROME_EXE;
const base = process.env.PROBE_BASE || 'http://127.0.0.1:2083/subs';

const jar = fs.readFileSync('jarB.txt', 'utf8');
const cookies = [];
for (const line of jar.split('\n')) {
  if (!line || line.startsWith('#')) continue;
  const f = line.split('\t');
  if (f.length < 7) continue;
  cookies.push({ name: f[5], value: f[6], domain: '127.0.0.1', path: f[2] || '/' });
}
console.log('COOKIES:', cookies.map(c => c.name).join(',') || '(none)');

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

await page.setCookie(...cookies);

for (const p of ['/panel/inbounds', '/panel/clientTemplates', '/panel/tunnels', '/panel/clients']) {
  logs = [];
  try {
    await page.goto(base + p, { waitUntil: 'networkidle2', timeout: 45000 });
  } catch (e) {
    logs.push('goto: ' + e.message);
  }
  await new Promise(r => setTimeout(r, 3000));
  const st = await page.evaluate(() => {
    const app = document.querySelector('#app');
    return {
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
