const { test } = require('node:test');
const assert = require('node:assert/strict');
const { chromium } = require('playwright');
const { expect } = require('playwright/test');

test('Studio history displays timing from both attempts', async t => {
  const baseURL = process.env.HARNESS_TEST_URL;
  const browser = await chromium.launch({ headless: true, args: ['--no-sandbox'] });
  t.after(() => browser.close());
  const page = await browser.newPage({ locale: 'en-US' });
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.on('console', msg => {
    if (msg.type() === 'error') errors.push(`${msg.location().url} ${msg.text()}`);
  });
  await page.addInitScript(() => localStorage.setItem('hubui.taskStatusFilter', 'completed'));
  await page.route('**/*', async route => {
    const url = new URL(route.request().url());
    if (url.origin !== new URL(baseURL).origin) return route.fulfill({ status: 204 });
    if (url.pathname === '/api/tasks/delivery/timing') {
      const response = await route.fetch();
      const spans = await response.json();
      const start = Date.parse('2026-11-27T12:01:00Z');
      function record(stage, offset, duration) {
        spans.push({ attempt: 'retry', stage, wall_ms: duration,
          started_at: new Date(start + offset).toISOString(),
          ended_at: new Date(start + offset + duration).toISOString() });
      }
      record('workflow_total', -60000, 2285291);
      record('ci_wait', 0, 61514);
      record('ci_wait', 1000, 1703);
      record('ci_wait', 5000, 8316);
      record('ci_wait', 61514, 350982);
      record('codex_session_wait', 412496, 1206204);
      record('implementation', 412496, 0);
      return route.fulfill({ json: spans });
    }
    if (url.pathname === '/api/agent-auth') {
      return route.fulfill({ json: { ok: true, auth: { required: false, ready: true, state: 'ready' } } });
    }
    if (url.pathname === '/api/github/repos') return route.fulfill({ json: { ok: true, repos: [] } });
    if (url.pathname === '/api/commit-signing') return route.fulfill({ json: { ok: true, signing: { ready: true } } });
    return route.continue();
  });
  await page.goto(`${baseURL}/#current-work`);
  const task = page.locator('#task-list .task[data-request-id="delivery"]');
  const timing = task.locator('.task-stage-timing');
  const timingSummary = timing.getByText('Stage timing', { exact: true });
  await timingSummary.click({ timeout: 5000 });
  await expect(timing.locator('p')).toHaveText('Elapsed 38m 5.291s · Codex session wait 20m 6.204s · CI wait 7m 17.496s · Queue wait 1s · Measured agent time 3s');
  await expect(timing.getByText('CI wait · 1,703 ms')).toBeHidden();
  await timing.getByText('CI probes (2)').click();
  await expect(timing.getByText('CI wait · 1,703 ms')).toBeVisible();
  await expect(timing.getByText('CI wait · 8,316 ms')).toBeVisible();
  await expect(timing.getByText('Implementation · 0 ms')).toBeHidden();
  await expect(timing.getByText('Attempt 1')).toBeVisible();
  await expect(timing.getByText('Attempt 2')).toBeVisible();
  await expect(timing.getByText('Implementation · 5,000 ms · Agent 3,000 ms')).toBeVisible();
  const priorWait = timing.locator('li').filter({ hasText: 'CI wait · 5,000 ms' });
  await expect(priorWait).toBeVisible();
  const retryQueue = timing.locator('li').filter({ hasText: 'Queue wait · 1,000 ms' });
  await expect(retryQueue).toBeVisible();
  await expect(priorWait.locator('time').nth(0)).toHaveAttribute('datetime', '2026-11-27T12:00:05Z');
  await expect(priorWait.locator('time').nth(1)).toHaveAttribute('datetime', '2026-11-27T12:00:10Z');
  await expect(retryQueue.locator('time').nth(0)).toHaveAttribute('datetime', '2026-11-27T12:00:10Z');
  await expect(timing.getByText('CI wait · 20,000 ms')).toBeVisible();
  await expect(timing.getByText('Draft verification · 1,000 ms', { exact: true })).toBeVisible();
  await expect(timing.getByText('Draft verification · 3,000 ms · Deterministic')).toBeVisible();
  await expect(timing.getByText('Draft verification · 2,000 ms · Agent Unknown')).toBeVisible();
  await expect(timing.getByText('Mark ready · Unknown')).toBeVisible();
  await expect(timing.getByText('Workflow total · 60,000 ms')).toBeVisible();
  await expect(timing.locator('time[datetime="2026-11-27T12:01:00Z"]').first()).toBeVisible();
  await timingSummary.click();
  await expect(timing).toHaveJSProperty('open', false);
  assert.deepEqual(errors, []);
});
