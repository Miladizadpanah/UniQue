// Temporary browser probe for the E2E PG workflow: logs in through the real
// UI (admin/admin, seeded by the workflow), then loads the three
// reported-broken panel pages (and Clients as a control) in headless Chrome
// under the production base path, printing whether Vue actually mounted plus
// every console error / page error / failed request. Delete with the E2E
// workflow once the regression is fixed.
import puppeteer from 'puppeteer-core';

const exe = process.env.CHROME_EXE;
const base = process.env.PROBE_BASE || 'http://127.0.0.1:2083/subs';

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

// Real UI login, exactly like the operator.
await page.goto(base + '/login', { waitUntil: 'networkidle2', timeout: 45000 });
await page.type('#lgt-user', 'admin', { delay: 20 });
await page.type('#lgt-pass', 'admin', { delay: 20 });
await page.evaluate(() => {
  const b = [...document.querySelectorAll('button')].find(x => /log\s?in/i.test(x.textContent));
  if (b) b.click();
});
await new Promise(r => setTimeout(r, 3000));
const afterLogin = await page.evaluate(() => document.body.innerText.slice(0, 200).replace(/\s+/g, ' '));
console.log('AFTER-LOGIN:', page.url(), JSON.stringify(afterLogin));
logs.forEach(l => console.log(`  LOG login ${l}`));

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
