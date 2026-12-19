const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

test('provider protocol is an independent, keyboard-accessible filter', async () => {
  const { chromium } = require(process.env.AI_PROXY_PLAYWRIGHT || 'playwright');
  const output = process.env.AI_PROXY_UI_OUTPUT || path.resolve('artifacts/provider-format-ui');
  const web = path.resolve(__dirname, '../web');
  fs.mkdirSync(output, { recursive: true });
  const providers = [
    ...Array.from({ length: 16 }, (_, i) => ({ name: `endpoint-${i + 1}`, model_id: 'shared', priority: 1, format: 'openai' })),
    { name: 'endpoint-17', model_id: 'shared', priority: 1, format: 'anthropic' },
    { name: 'endpoint-18', model_id: 'exclusive', priority: 2, format: 'anthropic' },
    { name: 'legacy', model_id: 'shared', priority: 1 }
  ];
  const snapshot = { total_client_req: 0, total_req: 0, total_success: 0, total_fail: 0, total_canceled: 0, running: true,
    configured_priorities: [1, 2], providers, recent_attempts: [], recent_requests: [], curves: [], latency_curve: [], cb: [] };
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } });
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    const base = 'http://dashboard.test';
    await page.route(base + '/**', route => {
      const name = new URL(route.request().url()).pathname;
      if (name === '/api/stats') return route.fulfill({ json: snapshot });
      if (name === '/api/version') return route.fulfill({ json: { version: 'v-test', commit: 'fixture' } });
      if (name === '/api/usage') return route.fulfill({ json: { today: '2026-11-17', hour: 2, timezone: 'UTC+08:00', total: {}, days: {}, hours: {} } });
      if (name === '/api/logs') return route.fulfill({ contentType: 'text/event-stream', body: 'retry: 60000\ndata: fixture log\n\n' });
      if (name === '/') return route.fulfill({ contentType: 'text/html; charset=utf-8', body: fs.readFileSync(path.join(web, 'index.html'), 'utf8').replaceAll('__DASHBOARD_VERSION__', 'v-test').replaceAll('__DASHBOARD_ASSET__', 'fixture') });
      if (/^\/[a-z-]+\.(js|css)$/.test(name)) return route.fulfill({ path: path.join(web, name.slice(1)) });
      return route.fulfill({ status: 404 });
    });
    await page.goto(base);
    await page.locator('#tabProviders').click();
    const rows = page.locator('#providerBody tr');
    const protocol = value => page.locator(`#providerFormats input[value="${value}"]`);
    const select = value => page.locator(`#providerFormats label:has(input[value="${value}"])`).click();
    const names = () => page.locator('#providerBody .provider-name').allTextContents();
    await rows.first().waitFor();
    assert.ok(await protocol('all').isChecked());
    assert.match(await page.locator('#providerCount').innerText(), /19 \/ 19.*全部格式/);
    await page.locator('#providerNext').click();
    assert.equal(await page.locator('#providerPageNumber').innerText(), '2 / 2');

    await select('openai');
    assert.ok(await protocol('openai').isChecked());
    assert.equal(await page.locator('#providerPageNumber').innerText(), '1 / 2');
    assert.match(await page.locator('#providerCount').innerText(), /16 \/ 16.*OpenAI/);
    assert.deepEqual(new Set(await rows.locator('.provider-format-tag').allTextContents()), new Set(['OpenAI']));
    for (const id of ['providerViews', 'providerGroups']) {
      assert.equal(await page.locator(`#${id} button`).first().locator('.chip-count').innerText(), '16');
    }

    await protocol('openai').press('ArrowRight');
    assert.ok(await protocol('anthropic').isChecked());
    assert.equal(await page.locator('#providerPageNumber').innerText(), '1 / 1');
    assert.deepEqual(await names(), ['endpoint-18', 'endpoint-17']);
    await page.locator('#modelFilter').selectOption('exclusive');
    assert.deepEqual(await names(), ['endpoint-18']);
    await select('openai');
    assert.equal(await page.locator('#modelFilter').inputValue(), 'exclusive');
    assert.equal(await rows.count(), 0);
    assert.ok(await page.locator('#providerEmpty').isVisible());

    await page.locator('#tabLogs').click();
    assert.ok(!(await page.locator('#providerFormats').isVisible()));
    assert.equal(await page.locator('#tabLogs').getAttribute('aria-selected'), 'true');
    await page.locator('#tabProviders').click();
    assert.ok(await protocol('openai').isChecked());
    await page.locator('#resetFilters').click();
    assert.ok(await protocol('all').isChecked());
    assert.match(await page.locator('#providerCount').innerText(), /19 \/ 19/);
    await page.locator('#paneProviders').screenshot({ path: path.join(output, 'provider-format-desktop.png') });
    await page.setViewportSize({ width: 390, height: 844 });
    await select('anthropic');
    assert.equal(await rows.count(), 2);
    assert.equal(await page.locator('#providerFormats').evaluate(el => el.scrollWidth - el.clientWidth), 0);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), 0);
    await page.locator('#paneProviders').screenshot({ path: path.join(output, 'provider-format-mobile.png') });
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});
