// HARNESS_TEST_URL=http://127.0.0.1:7777 node --test internal/web/tests/mobile_navigation.cjs
// Requires Playwright/Chromium. All APIs use fixtures; no tasks or settings are changed.
const { before, after, test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');
const { expect } = require('playwright/test');
const baseURL = process.env.HARNESS_TEST_URL || 'http://127.0.0.1:7777';
let browser;
before(async () => { browser = await chromium.launch({ headless: true, args: ['--no-sandbox'] }); });
after(async () => { await browser?.close(); });

async function openPage(t, hash, viewport = { width: 430, height: 932 }, mobile = true, fixtureTasks, stats = {}) {
  const page = await browser.newPage({ viewport, isMobile: mobile, hasTouch: mobile });
  page.setDefaultTimeout(10000);
  t.after(() => page.close());
  const errors = [], writes = [];
  page.on('pageerror', error => errors.push(error.message));
  t.after(() => assert.deepEqual(errors, [], 'no browser JavaScript errors'));
  const now = new Date().toISOString();
  const tasks = fixtureTasks ?? Array.from({ length: 24 }, (_, i) => ({
    request_id: `mobile-${i}`, prompt: `Task ${i + 1}: Improve repository navigation and support long descriptions on mobile devices`,
    prompt_is_user_input: true, repo: 'example/mobile-project', status: i < 16 ? 'running' : 'completed',
    stage: 'agent', source: 'prompt', agent_harness: 'codex',
    started_at: now, updated_at: now,
    controls: { pause: true, stop: true }, logs: [{ text: 'Example terminal output', stream: 'stdout' }],
  }));
  await page.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith('/d3.min.js') && stats.source_mix) {
      const d3Script = path.resolve(path.dirname(require.resolve('d3')), '../dist/d3.min.js');
      return route.fulfill({ path: d3Script, contentType: 'application/javascript' });
    }
    if (url.origin !== new URL(baseURL).origin) return route.abort();
    if (!url.pathname.startsWith('/api/')) return route.continue();
    if (route.request().method() !== 'GET') writes.push(url.pathname);
    let json = { ok: true };
    if (url.pathname === '/api/status') json = {
      events: [], repositories: [], stats, resources: {},
      ...(typeof tasks === 'function' ? tasks() : { tasks }),
    };
    if (url.pathname === '/api/agent-auth') json.auth = { required: false, ready: true, harness: 'codex', state: 'ready' };
    if (url.pathname === '/api/review-settings') json.settings = {
      review_level: 'off', default_library_enabled: true, json_enabled: true, chat_enabled: true, github_issues_enabled: true,
      workflow_enabled: true,
    };
    if (url.pathname === '/api/github/repos') json.repos = Array.from({ length: 40 }, (_, i) => ({
      name: `project-${i + 1}`, full_name: `example/project-${i + 1}`, description: 'An example repository for mobile navigation.', private: false,
    }));
    if (url.pathname === '/api/library') json.tasks = Array.from({ length: 24 }, (_, i) => ({
      name: `task-${i}`, displayName: `Library task ${i + 1}`, type: 'quality',
      description: 'Review and improve the repository with focused changes.', prompt: 'Example prompt',
    }));
    // These fixtures inject snapshots directly. Stop EventSource reconnects
    // from clearing a snapshot queued for rendering by a test.
    if (url.pathname === '/api/stream') return route.fulfill({ status: 204 });
    return route.fulfill({ json });
  });
  await page.goto(`${baseURL}/#${hash}`);
  await page.waitForFunction(() => document.querySelector('.page-bottom-dock')?.dataset.bottomDockReady === 'true');
  return { page, writes };
}

function hasD3(t) {
  try {
    require.resolve('d3');
    return true;
  } catch (error) {
    if (error.code !== 'MODULE_NOT_FOUND') throw error;
    t.skip('d3 module not available');
    return false;
  }
}

for (const [name, viewport, mobile] of [
  ['desktop', { width: 1280, height: 900 }, false],
  ['phone', { width: 320, height: 844 }, true],
]) {
  test(`${name}: the latest system warning adjusts Studio spacing and stays dismissed`, async t => {
    const clockSkew = 60_000;
    let generatedAt = '2027-01-01T11:10:00Z';
    let rate = { core: { remaining: 100, limit: 5000, resetAt: '2027-01-01T12:00:00Z' } };
    const { page } = await openPage(t, 'studio-library', viewport, mobile, () => ({
      tasks: [], generated_at: generatedAt, github_rate: rate,
    }));
    await page.clock.install({ time: new Date(Date.parse(generatedAt) + clockSkew) });
    const studio = page.locator('.app.dashboard-app');
    const drawer = page.getByRole('complementary', { name: 'System notification' });
    const warning = page.locator('#system-notification-message');
    const toggle = page.getByRole('button', { name: 'System warning', exact: true });
    const dock = page.locator('.page-bottom-dock');
    const publish = async () => {
      generatedAt = await page.evaluate(skew => new Date(Date.now() - skew).toISOString(), clockSkew);
      await page.evaluate(snapshot => render({ ...state.snapshot, ...snapshot }), {
        generated_at: generatedAt, github_rate: rate,
      });
    };
    const bottomPadding = () => studio.evaluate(node => parseFloat(getComputedStyle(node).paddingBottom));
    const expectReservedSpace = async baseline => {
      await expect.poll(async () => {
        const bounds = await drawer.boundingBox();
        return Math.abs(await bottomPadding() - baseline - bounds.height);
      }).toBeLessThan(1);
    };
    await page.waitForFunction(() => state.snapshot?.github_rate?.core);
    const baseline = await bottomPadding();
    const baselineWidth = await page.evaluate(() => document.documentElement.scrollWidth);
    await expect(drawer).toBeHidden();

    rate = { ...rate, cooldownStartedAt: '2027-01-01T11:00:00Z', retryAt: '2027-01-01T11:30:00Z', discoveryPaused: true };
    const animatesBehindDock = await page.evaluate(github_rate => {
      render({ ...state.snapshot, github_rate });
      const panel = document.querySelector('.system-notification-drawer');
      const nav = document.querySelector('.page-bottom-dock');
      const animation = panel.getAnimations().find(item => item.animationName === 'system-notification-slide-up');
      animation.pause();
      animation.currentTime = animation.effect.getTiming().duration / 2;
      const bounds = nav.getBoundingClientRect();
      const layers = document.elementsFromPoint(bounds.x + bounds.width / 2, bounds.y + 5);
      animation.finish();
      return layers.indexOf(nav) >= 0 && layers.indexOf(panel) > layers.indexOf(nav);
    }, rate);
    assert.ok(animatesBehindDock, 'opening warning passes behind navigation');
    await expect(warning).toContainText('GitHub rate limited');
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await expectReservedSpace(baseline);
    const expandedPadding = await bottomPadding();
    const drawerBounds = await drawer.boundingBox();
    const dockBounds = await dock.boundingBox();
    assert.ok(drawerBounds.y + drawerBounds.height <= dockBounds.y + 1, 'warning sits above navigation');
    assert.ok(drawerBounds.x >= 0 && drawerBounds.x + drawerBounds.width <= viewport.width, 'warning fits horizontally');
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), baselineWidth, 'warning adds no horizontal overflow');

    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await expect(warning).not.toBeInViewport();
    await expectReservedSpace(baseline);
    const collapsedPadding = await bottomPadding();
    assert.ok(collapsedPadding > baseline && collapsedPadding < expandedPadding);
    if (mobile) {
      const stickyBottom = await page.locator('.prompt-actions').evaluate(node => parseFloat(getComputedStyle(node).bottom));
      assert.ok(Math.abs(stickyBottom - (collapsedPadding - 16)) < 1, 'sticky Library actions clear the collapsed drawer');
    }
    await publish();
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await page.getByRole('button', { name: 'Dismiss system warning' }).click();
    await expect(drawer).toBeHidden();
    await expect.poll(bottomPadding).toBe(baseline);
    rate = { ...rate, retryAt: '2027-01-01T11:45:00Z' };
    await publish();
    await expect(drawer).toBeHidden();
    await page.reload();
    await page.waitForFunction(() => state.snapshot?.github_rate?.retryAt);
    await expect(drawer).toBeHidden();
    await expect.poll(bottomPadding).toBe(baseline);

    delete rate.retryAt;
    await publish();
    await expect(warning).toHaveText('New issue, review, and workflow scans are paused to reserve requests for work already in progress.');
    await expect(drawer).toBeVisible();
    rate = { ...rate, cooldownStartedAt: '2027-01-01T11:10:00Z', retryAt: '2027-01-01T11:15:00Z' };
    await publish();
    await expect(warning).toContainText('GitHub rate limited');
    rate = { ...rate, retryAt: '2027-01-01T11:20:00Z' };
    await publish();
    await page.clock.fastForward('05:01');
    await expect(warning).toContainText('GitHub rate limited');
    await page.clock.fastForward('05:00');
    await expect(warning).toContainText('scans are paused');
    await page.clock.fastForward('40:00');
    await expect(drawer).toBeHidden();
    await expect.poll(bottomPadding).toBe(baseline);

    rate = { retryAt: '2027-01-01T12:01:00Z' };
    await publish();
    await expect(warning).toContainText('GitHub rate limited');
    await toggle.click();
    await expectReservedSpace(baseline);
    await page.clock.fastForward('00:30');
    await page.evaluate(() => render(state.snapshot));
    await expect(drawer).toBeVisible();
    await page.clock.fastForward('00:30');
    await expect(drawer).toBeHidden();
    await expect.poll(bottomPadding).toBe(baseline);

    rate = { retryAt: '2027-01-01T12:10:00Z' };
    await publish();
    await expect(warning).toContainText('GitHub rate limited');
    rate = {};
    await publish();
    await expect(drawer).toBeHidden();
    await expect.poll(bottomPadding).toBe(baseline);
  });
}

test('phone Dashboard returns focus to More when a warning is dismissed', async t => {
  const { page } = await openPage(t, 'dashboard', { width: 320, height: 844 }, true, () => ({
    tasks: [], github_rate: { retryAt: new Date(Date.now() + 60_000).toISOString() },
  }), { total_tasks: 1 });
  const more = page.getByRole('button', { name: 'More navigation' });
  await expect(more).toHaveAttribute('aria-expanded', 'false');
  await expect(page.locator('[data-app-display="dashboard"].active')).toHaveAttribute('aria-current', 'true');

  await page.getByRole('button', { name: 'Dismiss system warning' }).press('Enter');
  await expect(page.getByRole('complementary', { name: 'System notification' })).toBeHidden();
  await expect(more).toBeFocused();
});

test('short phone viewport keeps warning dismissal reachable and details scrollable', async t => {
  const generatedAt = new Date().toISOString();
  const { page } = await openPage(t, 'studio-library', { width: 320, height: 120 }, true, () => ({
    tasks: [], generated_at: generatedAt,
    github_rate: { retryAt: new Date(Date.parse(generatedAt) + 60_000).toISOString() },
  }));
  const drawer = page.getByRole('complementary', { name: 'System notification' });
  await expect(drawer).toBeVisible();
  await expect(drawer.locator('.system-notification-drawer')).toHaveCSS('transform', 'none');
  const dismiss = page.getByRole('button', { name: 'Dismiss system warning' });
  await expect(dismiss).toBeInViewport({ ratio: 1 });

  const details = page.locator('#system-notification-details > div');
  await details.hover();
  await page.mouse.wheel(0, 100);
  await expect.poll(() => details.evaluate(node => node.scrollTop)).toBeGreaterThan(0);

  await dismiss.click();
  await expect(drawer).toBeHidden();
});

test('320px: legends fit inside both charts and leave room for the focused share', async t => {
  if (!hasD3(t)) return;
  const sourceMix = ['Chat', 'Prompt', 'Library', 'GitHub Issues', 'JSON']
    .map(name => ({ name, tasks: name === 'GitHub Issues' ? 3 : 1 }));
  const { page } = await openPage(t, 'dashboard', { width: 320, height: 844 }, true, [], {
    source_mix: sourceMix, total_tasks: 7, running_tasks: 2, paused_tasks: 1,
    pending_tasks: 1, stopped_tasks: 1, completed_tasks: 1, failed_tasks: 1,
  });
  await assertFits(page);
  for (const [id, count] of [['dashboard-source-chart', 5], ['dashboard-task-chart', 6]]) {
    const legend = page.locator(`#${id} .dashboard-d3-legend-item`);
    await legend.nth(count - 1).waitFor();
    const overflowingLabels = await legend.evaluateAll(items => {
      const svg = items[0].ownerSVGElement;
      const bounds = svg.getBoundingClientRect();
      const card = svg.parentElement.getBoundingClientRect();
      const ring = svg.querySelector('.dashboard-d3-root').getBoundingClientRect();
      const labels = items.map(item => item.getBoundingClientRect());
      return items.filter((_item, index) => {
        const label = labels[index];
        return label.left < bounds.left || label.right > bounds.right ||
          label.top < ring.bottom || label.bottom > Math.min(bounds.bottom, card.bottom) ||
          labels.slice(0, index).some(previous =>
            label.top < previous.bottom && label.bottom > previous.top &&
            label.left < previous.right && label.right > previous.left);
      }).map(item => item.textContent);
    });
    assert.deepEqual(overflowingLabels, [], `${id}: legend entries fit below the ring without overlap`);
  }
  const chart = page.locator('#dashboard-source-chart');
  const slices = chart.locator('.dashboard-d3-slice');
  await slices.nth(3).focus();
  assert.equal(await chart.locator('.dashboard-d3-legend-item svg').count(), 5);
  assert.equal(await chart.locator('.dashboard-d3-center-value').textContent(), '42.9%');
  const overlapsRing = await chart.evaluate(svg => {
    const slices = [...svg.querySelectorAll('.dashboard-d3-slice')];
    return [...svg.querySelectorAll('.dashboard-d3-center-value, .dashboard-d3-center-label')].some(text => {
      const { x, y, width, height } = text.getBBox();
      return [x, x + width / 2, x + width].some(px =>
        [y, y + height / 2, y + height].some(py =>
          slices.some(slice => slice.isPointInFill(new DOMPoint(px, py)))));
    });
  });
  assert.equal(overlapsRing, false, 'focused percentage and label fit inside the ring');

  const viewBox = await chart.getAttribute('viewBox');
  const taskChart = page.locator('#dashboard-task-chart');
  const taskViewBox = await taskChart.getAttribute('viewBox');
  await page.setViewportSize({ width: 932, height: 430 });
  await page.waitForFunction(previous => document.querySelector('#dashboard-source-chart').getAttribute('viewBox') !== previous, viewBox);
  assert.notEqual(await taskChart.getAttribute('viewBox'), taskViewBox);
  assert.equal(await slices.nth(3).evaluate(node => node === document.activeElement), true);
  assert.equal(await chart.locator('.dashboard-d3-center-value').textContent(), '42.9%');
  assert.equal(await chart.locator('.dashboard-d3-center-label').textContent(), 'GitHub Issues');

  await chart.focus();
  assert.equal(await chart.locator('.dashboard-d3-center-value').textContent(), '7');
  assert.equal(await chart.locator('.dashboard-d3-center-label').textContent(), 'prompts');
});

test('resizing the source chart keeps the share for a stationary pointer over a slice', async t => {
  if (!hasD3(t)) return;
  const { page } = await openPage(t, 'dashboard', { width: 1000, height: 900 }, false, [], {
    source_mix: [{ name: 'Chat', tasks: 1 }, { name: 'GitHub Issues', tasks: 3 }],
    total_tasks: 4,
  });
  const chart = page.locator('#dashboard-source-chart');
  const slice = chart.getByLabel(/^GitHub Issues:/);
  const value = chart.locator('.dashboard-d3-center-value');
  const label = chart.locator('.dashboard-d3-center-label');
  await slice.scrollIntoViewIfNeeded();
  const box = await slice.boundingBox();
  const pointer = { x: box.x + box.width * 0.1, y: box.y + box.height * 0.5 };
  await page.mouse.move(pointer.x, pointer.y);
  assert.equal(await value.textContent(), '75%');

  const viewBox = await chart.getAttribute('viewBox');
  await page.setViewportSize({ width: 1010, height: 900 });
  await page.waitForFunction(previous => document.querySelector('#dashboard-source-chart').getAttribute('viewBox') !== previous, viewBox);
  assert.equal(await slice.evaluate((node, { x, y }) => document.elementFromPoint(x, y) === node, pointer), true);
  assert.equal(await chart.locator('.dashboard-d3-slice.is-active').count(), 1);
  assert.equal(await value.textContent(), '75%');
  assert.equal(await label.textContent(), 'GitHub Issues');

  const chatSlice = chart.getByLabel(/^Chat:/);
  await chatSlice.focus();
  const focusedViewBox = await chart.getAttribute('viewBox');
  await page.setViewportSize({ width: 1020, height: 900 });
  await page.waitForFunction(previous => document.querySelector('#dashboard-source-chart').getAttribute('viewBox') !== previous, focusedViewBox);
  assert.equal(await chatSlice.evaluate(node => node === document.activeElement), true);
  assert.equal(await slice.evaluate(node => node.matches(':hover')), true);
  assert.equal(await value.textContent(), '25%');
  assert.equal(await label.textContent(), 'Chat');

  await chart.focus();
  await page.mouse.move(0, 0);
  assert.equal(await chart.locator('.dashboard-d3-slice.is-active').count(), 0);
  assert.equal(await value.textContent(), '4');
  assert.equal(await label.textContent(), 'prompts');
});

async function assertFits(page) {
  const geometry = await page.evaluate(() => {
    const dock = document.querySelector('.page-bottom-dock').getBoundingClientRect();
    return { width: innerWidth, client: document.documentElement.clientWidth, scroll: document.documentElement.scrollWidth,
      dockLeft: dock.left, dockRight: dock.right, dockBottom: dock.bottom, height: innerHeight };
  });
  assert.equal(geometry.width, geometry.client, 'layout viewport must not expand beyond the phone');
  assert.equal(geometry.scroll, geometry.client, 'no horizontal page overflow');
  assert.ok(geometry.dockLeft >= 0 && geometry.dockRight <= geometry.client + 1, 'dock fits horizontally');
  assert.ok(geometry.dockBottom <= geometry.height + 1, 'navigation remains onscreen');
}

test('320px: JSON sits next to Workflow and primary dock labels fit', async t => {
  const { page } = await openPage(t, 'studio-builder', { width: 320, height: 844 });
  await page.locator('#github-issues-dock-link').waitFor();
  await page.locator('#workflow-dock-link').waitFor();
  await page.locator('#workflow-dock-link + #prompt-mode-json').waitFor();
  const labels = await page.locator('.prompt-mode-tabs-dock > .prompt-mode-link:visible .prompt-mode-mobile-label')
    .evaluateAll(nodes => nodes.map(node => node.getBoundingClientRect().toJSON()));
  assert.ok(labels.every(({ left }, i) => i === 0 || left >= labels[i - 1].right), 'dock labels do not overlap');
  await assertFits(page);
});

for (const viewport of [{ width: 390, height: 844 }, { width: 430, height: 932 }, { width: 440, height: 956 }, { width: 932, height: 430 }, { width: 430, height: 500 }]) {
  test(`phone ${viewport.width}×${viewport.height}: navigate, scroll to the last library entry, and keep Run accessible`, async t => {
    const { page } = await openPage(t, 'studio-library', viewport);
    await page.locator('.library-task-option').last().waitFor();
    assert.equal(await page.locator('#github-issues-dock-link').isVisible(), true, 'GitHub Issues is a primary mobile destination');
    assert.equal(await page.locator('#github-issues-dock-link').evaluate(node => node.parentElement.id), '');
    await assertFits(page);
    const last = page.locator('.library-task-option-toggle').last();
    await last.scrollIntoViewIfNeeded();
    await last.tap();
    assert.equal(await page.locator('.library-task-option-toggle').last().getAttribute('aria-pressed'), 'true');
    assert.ok(await page.evaluate(() => scrollY > 0), 'the document scrolls through entries');
    const submit = await page.locator('#local-prompt-submit').boundingBox();
    const dock = await page.locator('.page-bottom-dock').boundingBox();
    assert.ok(submit.y >= 0 && submit.y + submit.height <= dock.y + 1, 'Run is above the dock');
    await page.locator('#prompt-mode-json').tap();
    await page.waitForFunction(() => document.body.dataset.promptMode === 'json');
    assert.equal(await page.locator('#mobile-dock-more').getAttribute('aria-expanded'), 'false');
    await assertFits(page);
    await page.locator('#task-view-dock-link').tap();
    await page.locator('#task-list .task').last().waitFor();
    await page.locator('#task-list .task').last().scrollIntoViewIfNeeded();
    assert.ok(await page.locator('#task-panel .task-scroll').evaluate(node => node.scrollTop > 0));
    await assertFits(page);
    await page.locator('#task-history-toggle').tap();
    await page.waitForFunction(() => document.querySelectorAll('#task-list .task').length === 24);
    await page.locator('#task-list .task').last().scrollIntoViewIfNeeded();
  });
}

test('swiping from a task action scrolls without firing it; tapping still opens output', async t => {
  const { page, writes } = await openPage(t, 'current-work');
  const output = page.locator('#task-list .task-output-toggle').first();
  await output.waitFor();
  const box = await output.boundingBox();
  const client = await page.context().newCDPSession(page);
  const x = box.x + box.width / 2, y = box.y + box.height / 2;
  await client.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x, y }] });
  assert.equal(await page.locator('#task-fullscreen').getAttribute('aria-hidden'), 'true', 'touch-down must not activate output');
  for (let step = 1; step <= 8; step++) {
    await client.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [{ x, y: y - step * 20 }] });
  }
  await client.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
  assert.equal(await page.locator('#task-fullscreen').getAttribute('aria-hidden'), 'true');
  assert.deepEqual(writes, [], 'scrolling never sends task controls');
  await page.waitForFunction(() => document.querySelector('#task-panel .task-scroll').scrollTop > 0);
  await output.tap();
  await page.waitForFunction(() => document.querySelector('#task-fullscreen').getAttribute('aria-hidden') === 'false');
  await page.locator('#task-fullscreen-close').tap();
  await page.waitForFunction(() => document.querySelector('#task-fullscreen').getAttribute('aria-hidden') === 'true');
});

test('running tasks omit the status icon and always expose their original prompt', async t => {
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false);
  const task = page.locator('#task-list .task').first();
  await task.waitFor();
  assert.equal(await task.locator('.badge').count(), 0, 'running task has no status icon');

  const prompt = task.locator('.task-prompt-toggle');
  const originalPrompt = await task.locator('.task-id').getAttribute('title');
  await prompt.waitFor();
  await prompt.click();
  await page.locator('#task-prompt-modal:not(.hidden)').waitFor();
  assert.equal(await page.locator('#task-prompt-modal-body').textContent(), originalPrompt);
});

test('task card shows an icon-only GitHub repository link named for its destination', async t => {
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false);
  const repos = page.locator('#task-list .task').first().locator('.task-meta-sites');
  const link = repos.getByRole('link', { name: 'example/mobile-project', exact: true });
  const url = 'https://github.com/example/mobile-project';
  await link.locator('svg.lucide-link').waitFor();
  assert.equal((await repos.innerText()).trim(), '');
  assert.equal(await link.getAttribute('title'), 'example/mobile-project');
  assert.equal(await link.getAttribute('href'), url);

  await page.evaluate(() => { window.open = url => { window.openedRepo = url; }; });
  await link.click();
  assert.equal(await page.evaluate(() => window.openedRepo), url);
});

test('workflow tasks show a live app link only once its URL exists', async t => {
  const url = 'https://example.com/preview';
  const now = new Date().toISOString();
  const workflowTask = {
    repo: 'example/mobile-project', status: 'running', stage: 'workflow',
    started_at: now, updated_at: now,
  };
  const { page } = await openPage(t, 'current-work', { width: 430, height: 932 }, true, [
    { ...workflowTask, request_id: 'pending-preview', prompt: 'Pending preview' },
    { ...workflowTask, request_id: 'ready-preview', prompt: 'Ready preview', live_app_url: url },
  ]);
  await page.evaluate(() => localStorage.setItem('hubui.theme', 'pink'));
  await page.reload();
  await page.waitForFunction(() => document.documentElement.classList.contains('pink'));
  await page.evaluate(() => { window.open = url => { window.openedPreview = url; }; });
  const pending = page.locator('#task-list .task').filter({ hasText: 'Pending preview' });
  const ready = page.locator('#task-list .task').filter({ hasText: 'Ready preview' });
  const app = ready.getByRole('link', { name: 'Open live app' });
  await pending.waitFor();
  await ready.waitFor();
  assert.equal(await page.locator('#task-list .lucide-spotlight').count(), 0);
  assert.equal(await pending.getByRole('link', { name: 'Open live app' }).count(), 0);
  assert.equal(await pending.getByRole('link', { name: 'example/mobile-project' }).count(), 1);
  assert.equal(await app.getAttribute('href'), url);
  await app.tap();
  assert.equal(await page.evaluate(() => window.openedPreview), url);
  await assertFits(page);
});

test('task card distinguishes the titled pull request from the merged pull request', async t => {
  const trackedURL = 'https://github.com/example/project/pull/10';
  const titledURL = 'https://github.com/example/other-project/pull/20';
  const untitledURL = 'https://github.com/example/project/pull/30';
  const now = new Date().toISOString();
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [{
    request_id: 'multi-repo', prompt: 'Original prompt', repo: 'example/project',
    status: 'merged', started_at: now, updated_at: now,
    pr_url: trackedURL, pr_title_url: titledURL,
    pr_title: 'Improve repository navigation',
  }, {
    request_id: 'untitled-pr', prompt: 'Untitled PR prompt', repo: 'example/project',
    status: 'completed', started_at: now, updated_at: now, pr_url: untitledURL,
  }, {
    request_id: 'running-pr', prompt: 'Running PR prompt', repo: 'example/project',
    status: 'running', started_at: now, updated_at: now, pr_title_url: titledURL,
    issue_title: 'Original issue title', pr_title: 'Improve repository navigation',
  }, {
    request_id: 'queued-issue', prompt: 'Full issue prompt', repo: 'example/project',
    status: 'pending', started_at: now, updated_at: now, issue_title: 'Original issue title',
  }]);

  const queuedIssue = page.locator('#task-list .task[data-request-id="queued-issue"]');
  assert.equal(await queuedIssue.locator('.task-id').textContent(), 'Original issue title');
  const runningTask = page.locator('#task-list .task[data-request-id="running-pr"]');
  assert.equal(await runningTask.locator('.task-id').textContent(), 'Improve repository navigation');
  assert.equal(await runningTask.locator('a.task-progress-step[title^="GitHub:"]').getAttribute('href'), titledURL);
  await page.locator('#task-history-toggle').click();
  const task = page.locator('#task-list .task[data-request-id="multi-repo"]');
  await task.locator('.task-github-link').waitFor();
  assert.match(await task.locator('.task-id').textContent(), /Improve repository navigation/);
  assert.equal(await task.locator('.task-github-link').getAttribute('href'), titledURL);
  const mergedBadge = task.getByRole('link', { name: `Merged pull request: ${trackedURL}` });
  assert.equal(await mergedBadge.getAttribute('href', { timeout: 2000 }), trackedURL);
  assert.equal(await mergedBadge.getAttribute('title'), `Merged pull request: ${trackedURL}`);
  await page.evaluate(() => { window.open = url => { window.openedPR = url; }; });
  await mergedBadge.click();
  assert.equal(await page.evaluate(() => window.openedPR), trackedURL);
  const untitledTask = page.locator('#task-list .task[data-request-id="untitled-pr"]');
  assert.equal(await untitledTask.locator('.task-github-link').getAttribute('href'), untitledURL);

  await task.locator('.task-output-toggle').click();
  const result = page.locator('#task-fullscreen-result');
  await result.locator('.task-result-link').waitFor();
  const status = result.getByRole('button', { name: /PR Merged/ });
  await status.locator('svg.lucide-git-merge').waitFor();
  const details = result.locator('.task-progress-details');
  assert.equal(await details.isVisible(), false);
  await status.click();
  await details.getByText(/Pull request merged/).waitFor();
  assert.equal(await result.locator('.task-result-link').getAttribute('href'), trackedURL);
});

test('task output discloses GitHub check wait and recovery on the same task', async t => {
  const task = {
    request_id: 'issue-checks', prompt: 'Update issue implementation', repo: 'example/project',
    status: 'pending', stage: 'checks', stage_status: 'waiting',
    warning: 'Verification will retry automatically.', updated_at: new Date().toISOString(),
    pr_url: 'https://github.com/example/project/pull/42',
    logs: [{ text: 'stage=checks action=wait_for_github_checks pending_checks=unit-tests', stream: 'meta' }],
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [task]);
  await page.locator('#task-list .task-output-toggle').click();
  const result = page.locator('#task-fullscreen-result');
  const details = result.locator('.task-progress-details');
  const checks = result.getByRole('button', { name: /Waiting for GitHub checks: unit-tests/ });
  assert.equal(await details.isVisible(), false);
  await checks.click();
  await details.getByText(task.warning, { exact: false }).waitFor();
  await page.evaluate(task => {
    queueStreamSnapshot(JSON.stringify({ ...state.snapshot, tasks: [{ ...task, status: 'running', stage_status: 'start', warning: '' }] }));
  }, task);
  await checks.waitFor({ state: 'hidden' });
  await details.waitFor();
  assert.equal((await details.textContent()).includes('Waiting for GitHub checks'), false);
  assert.equal(await page.locator('#task-list .task[data-request-id="issue-checks"]').count(), 1);
});

test('queued and paused tasks keep Stop in both task views', async t => {
  const now = new Date().toISOString();
  const tasks = ['queued', 'paused'].map(status => ({
    request_id: `stop-${status}`, prompt: `Stop ${status} task`, source: 'prompt',
    prompt_is_user_input: true, status, started_at: now, updated_at: now,
    controls: { stop: true }, logs: [],
  }));
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, tasks);
  for (const status of ['queued', 'paused']) {
    await page.locator(`#task-list .task[data-request-id="stop-${status}"] .task-stop`).waitFor();
  }
  const paused = page.locator('#task-list .task[data-request-id="stop-paused"]');
  const pausedStep = paused.getByRole('button', { name: /current\..*Paused/ });
  await pausedStep.locator('svg.lucide-pause').waitFor();
  assert.equal(await paused.locator('.task-progress.is-running').count(), 0);
  assert.equal(await paused.getByText('Paused', { exact: true }).count(), 0);
  await page.evaluate(() => {
    state.taskPanelView = 'prompt';
    render(state.snapshot, true);
  });
  for (const status of ['queued', 'paused']) {
    await page.locator(`#task-list .task[data-request-id="stop-${status}"] .task-stop`).waitFor();
  }
});

test('queued issue status details open by keyboard and touch', async t => {
  const now = new Date().toISOString();
  const task = {
    request_id: 'queued-issue', task_id: 'issue-42', source: 'github_issues',
    issue_title: 'Review issue task', status: 'queued', issue_state: 'awaiting_review',
    review_gate: 'Waiting for human approval',
    issue_attempts: [{ number: 1, request_id: 'queued-issue' }],
    started_at: now, updated_at: now,
  };
  const { page } = await openPage(t, 'current-work', { width: 390, height: 844 }, true, [task]);
  const card = page.locator('#task-list .task[data-request-id="queued-issue"]');
  const approval = card.getByRole('button', { name: 'Status: Waiting for human approval.' });
  const details = card.locator('.task-progress-details');
  await approval.locator('svg.lucide-clock-3').waitFor();
  assert.equal(await details.isVisible(), false);
  await approval.focus();
  await page.keyboard.press('Enter');
  await details.getByText('Status: Waiting for human approval.', { exact: true }).waitFor();

  await page.evaluate(next => render({ ...state.snapshot, tasks: [next] }), {
    ...task, review_gate: 'Waiting for unresolved review threads',
  });
  const threads = card.getByRole('button', { name: 'Status: Waiting for unresolved review threads.' });
  await details.getByText('Status: Waiting for unresolved review threads.', { exact: true }).waitFor();
  assert.equal(await threads.evaluate(node => node === document.activeElement), true);
  await page.keyboard.press('Escape');
  await details.waitFor({ state: 'hidden' });
  await threads.tap();
  await details.waitFor();
  await threads.tap();
  await details.waitFor({ state: 'hidden' });
});

test('initializing issue tasks show status in the aligned first workflow step', async t => {
  const now = new Date().toISOString();
  const issue = {
    request_id: 'initializing-issue', task_id: 'issue-42', source: 'github_issues',
    issue_title: 'Initialize issue task', status: 'running', stage: 'task',
    issue_state: 'reserving', workflow_triggered: true,
    github_issue_url: 'https://github.com/example/project/issues/42',
    issue_attempts: [{ number: 1, status: 'running' }],
    started_at: now, updated_at: now,
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [issue]);
  await page.emulateMedia({ reducedMotion: 'reduce' });
  const card = page.locator('#task-list .task[data-task-id="issue-42"]');
  const progress = card.locator('.task-progress');
  const first = progress.locator('.task-progress-step').first();
  for (const status of ['pending', 'queued']) {
    await page.evaluate(task => render({ ...state.snapshot, tasks: [task] }, true), {
      ...issue, status, issue_state: 'queued', stage_status: 'queued', execution_state: 'queued',
    });
    await expect(first.locator('svg.lucide-clock-3')).toBeVisible();
    await expect(first).toHaveAttribute('aria-current', 'step');
    await expect(first).toHaveAccessibleName(/Workflow: current\..*Queued/);
    await expect(first).toHaveCSS('border-top-style', 'dashed');
    await expect(progress.locator('.task-progress-details')).toBeHidden();
    await expect(card.getByText('Queued', { exact: true })).toHaveCount(0);
  }
  await first.click();
  await expect(progress.locator('.task-progress-details').getByText(/Queued/)).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(progress.locator('.task-progress-details')).toBeHidden();

  await page.evaluate(task => render({ ...state.snapshot, tasks: [task] }), {
    ...issue, status: 'pending', execution_state: 'waiting_for_github',
  });
  await expect(first.locator('img[src="/static/logos/github.svg"]')).toBeVisible();
  await expect(first).toHaveAttribute('aria-current', 'step');
  await expect(first).toHaveAccessibleName(/Workflow: current\..*Waiting for GitHub/);
  await expect(first).toHaveCSS('border-top-style', 'dashed');
  await expect(progress.locator('.task-progress-details')).toBeHidden();
  await first.click();
  await expect(progress.locator('.task-progress-details').getByText(/Waiting for GitHub/)).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(progress.locator('.task-progress-details')).toBeHidden();

  await page.evaluate(task => render({ ...state.snapshot, tasks: [task] }, true), issue);
  await expect(first).toHaveCSS('border-top-style', 'solid');
  for (const width of [1280, 320]) {
    await page.setViewportSize({ width, height: 900 });
    await first.locator('svg.lucide-diagram-flow-vertical').waitFor();
    assert.equal(await progress.getAttribute('data-current-step-id'), 'entry_workflow');
    assert.equal(await first.getAttribute('aria-current'), 'step');
    assert.match(await first.getAttribute('aria-label'), /Workflow: current\..*running/);
    assert.equal(await card.getByText('running', { exact: true }).count(), 0);
    assert.equal(await first.evaluate(marker => {
      const bounds = marker.getBoundingClientRect();
      const line = marker.closest('.task-progress-track').querySelector('.task-progress-line').getBoundingClientRect();
      return Math.abs(line.left - (bounds.left + bounds.width / 2)) < 1 &&
        Math.abs(line.top + line.height / 2 - (bounds.top + bounds.height / 2)) < 1;
    }), true, `${width}px`);
  }

  await card.locator('.task-output-toggle').click();
  const result = page.locator('#task-fullscreen-result');
  await result.locator('.task-current-state[data-progress-step="entry_workflow"] svg.lucide-diagram-flow-vertical').waitFor();
  assert.equal(await page.locator('#task-fullscreen-head-label').textContent(), issue.issue_title);
  assert.equal(await result.getByText('running', { exact: true }).count(), 0);
  await page.locator('#task-fullscreen-close').click();

  await page.evaluate(task => render({ ...state.snapshot, tasks: [task] }, true), { ...issue, stage: 'preflight' });
  await progress.locator('.current svg.lucide-wrench').waitFor();
  assert.equal(await first.evaluate(node => node.classList.contains('done')), true);
  assert.equal(await progress.getByRole('link', { name: 'Open issue on GitHub.' }).getAttribute('href'), issue.github_issue_url);
});

test('Prompt console starts with an icon and a title-only header', async t => {
  const task = {
    request_id: 'initializing-prompt', source: 'prompt', prompt: 'Initialize Prompt task',
    prompt_is_user_input: true, status: 'running', stage: 'task', updated_at: new Date().toISOString(),
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [task]);
  await page.locator('#task-list .task-output-toggle').click();
  assert.equal(await page.locator('#task-fullscreen-head-label').textContent(), task.prompt);
  const result = page.locator('#task-fullscreen-result');
  const icon = result.getByRole('button', { name: /^Prompt: .*Running/i });
  await icon.locator('svg.lucide-pencil').waitFor();
  assert.equal(await icon.getAttribute('data-progress-step'), 'entry_prompt');
  assert.equal(await result.locator('.task-progress-details').isVisible(), false);
});

test('issue console status details support keyboard, touch and live updates', async t => {
  const task = {
    request_id: 'waiting-issue', task_id: 'issue-42', source: 'github_issues',
    issue_title: 'Resume issue task', status: 'pending', stage: 'agent', stage_status: 'waiting_workspace',
    issue_attempts: [{ number: 1, request_id: 'waiting-issue' }],
    updated_at: new Date().toISOString(),
    logs: [{ stream: 'meta', text: 'action=wait_for_workspace reason=disk_space' }],
  };
  const { page } = await openPage(t, 'current-work', { width: 390, height: 844 }, true, [task]);
  await page.locator('#task-list .task-output-toggle').tap();
  const result = page.locator('#task-fullscreen-result');
  const details = result.locator('.task-progress-details');
  const disk = result.getByRole('button', { name: /Waiting for workspace disk space/ });
  await disk.waitFor();
  assert.equal(await details.isVisible(), false);
  await disk.focus();
  await page.keyboard.press('Enter');
  await details.getByText(/Waiting for workspace disk space/).waitFor();

  await page.evaluate(next => render({ ...state.snapshot, tasks: [next] }, true), {
    ...task, logs: [{ stream: 'meta', text: 'action=wait_for_workspace reason=host_memory_pressure' }],
  });
  const memory = result.getByRole('button', { name: /Waiting for available memory/ });
  await details.getByText(/Waiting for available memory/).waitFor();
  await expect(memory).toBeFocused();
  await page.keyboard.press('Escape');
  await details.waitFor({ state: 'hidden' });
  await page.locator('#task-fullscreen').waitFor();
  await memory.tap();
  await details.waitFor();
  await memory.tap();
  await details.waitFor({ state: 'hidden' });
});

test('simple task cards show the current step at full height before the title', async t => {
  const now = new Date().toISOString();
  const prompt = {
    request_id: 'simple-prompt', prompt: 'Update documentation', prompt_is_user_input: true,
    source: 'prompt', status: 'running', stage: 'agent', agent_harness: 'codex',
    started_at: now, updated_at: now,
  };
  const issue = {
    ...prompt, request_id: 'simple-issue', task_id: 'issue-42', source: 'github_issues',
    issue_title: 'Check the current step icon when this issue title wraps on a narrow screen',
    issue_state: 'running_agent', controls: { stop: true },
    issue_attempts: [{ number: 1, request_id: 'simple-issue', status: 'running' }],
  };
  const blocked = {
    ...issue, request_id: 'blocked-issue', task_id: 'issue-43', issue_title: 'Blocked issue',
    status: 'error', issue_state: 'blocked',
    issue_attempts: [{ number: 1, request_id: 'blocked-issue', status: 'error' }],
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [prompt, issue, blocked]);
  const toggle = page.locator('#task-view-toggle');
  const card = id => page.locator(`#task-list .task[data-request-id="${id}"]`);
  const issueCard = card(issue.request_id);
  await issueCard.locator('.task-progress[data-current-step-id="agent"]').waitFor();
  await toggle.click();
  const errorIcon = card(blocked.request_id).locator('.badge-icon svg.lucide-circle-alert');
  const agentIcon = card(prompt.request_id).locator('.task-current-state img.is-agent-logo');
  const iconSize = icon => icon.evaluate(node => {
    const { width, height } = getComputedStyle(node);
    return { width, height };
  });

  for (const width of [1280, 320]) {
    await page.setViewportSize({ width, height: 900 });
    for (const task of [prompt, issue]) {
      const stateIcon = card(task.request_id).locator('.task-current-state[data-progress-step="agent"]');
      await stateIcon.locator('img.is-agent-logo').waitFor();
      assert.equal(await stateIcon.evaluate(badge => {
        const card = badge.parentElement;
        const title = card.querySelector('.task-id');
        const bounds = badge.getBoundingClientRect();
        return badge === card.firstElementChild && badge.offsetHeight === card.clientHeight &&
          bounds.right < title.getBoundingClientRect().left && card.scrollWidth === card.clientWidth;
      }), true, `${task.request_id} at ${width}px`);
    }
    assert.deepEqual(await iconSize(errorIcon), await iconSize(agentIcon), `status icons at ${width}px`);
  }
  await issueCard.getByRole('button', { name: 'Stop task' }).waitFor();

  await page.evaluate(tasks => render({ ...state.snapshot, tasks }, true), [prompt, {
    ...issue, stage: 'pr', issue_state: 'running',
  }]);
  await issueCard.locator('.task-current-state[data-progress-step="pr"] svg.lucide-git-pull-request').waitFor();
  await toggle.click();
  await issueCard.locator('.task-progress[data-current-step-id="pr"]').waitFor();
  assert.equal(await issueCard.locator('.task-current-state').count(), 0);
});

test('open task output updates when review gate and receipt arrive after completion', async t => {
  const task = {
    request_id: 'review-task', prompt: 'Review changes', repo: 'example/project',
    status: 'completed', updated_at: new Date().toISOString(),
    pr_url: 'https://github.com/example/project/pull/12',
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [task]);
  await page.locator('#task-history-toggle').click();
  await page.locator('#task-list .task-output-toggle').click();
  const result = page.locator('#task-fullscreen-result');
  const success = result.getByRole('button', { name: /Task Success/ });
  await success.locator('svg.lucide-circle-check').waitFor();
  const details = result.locator('.task-progress-details');
  assert.equal(await details.isVisible(), false);
  assert.equal(await result.getByRole('link', { name: 'Open pull request on GitHub.' }).getAttribute('href'), task.pr_url);
  await success.focus();
  await page.keyboard.press('Enter');
  await details.getByText(/Pull request ready/).waitFor();

  const update = fields => page.evaluate(task => {
    queueStreamSnapshot(JSON.stringify({ ...state.snapshot, tasks: [task] }));
  }, { ...task, ...fields });
  const reviewGate = 'Waiting for a submitted clean review on the current pull request head.';
  await update({ review_gate: reviewGate });
  const gate = result.getByRole('button', { name: /Merge Gate/ });
  await gate.locator('svg.lucide-triangle-alert').waitFor();
  await details.getByText(reviewGate, { exact: false }).waitFor();
  await expect(gate).toBeFocused();
  const reviewURL = task.pr_url + '#pullrequestreview-42';
  await update({ review_gate: reviewGate, review_url: reviewURL });
  assert.equal(await result.getByRole('link', { name: 'Submitted review' }).getAttribute('href'), reviewURL);

  const error = 'Could not publish the pull request.';
  await update({ status: 'error', error });
  await result.getByRole('button', { name: /Task Failed/ }).locator('svg.lucide-circle-alert').waitFor();
  await details.getByText(error, { exact: false }).waitFor();
  await page.keyboard.press('Escape');
  await details.waitFor({ state: 'hidden' });
});

test('workflow-triggered tasks start with the Workflow icon and keep their task steps', async t => {
  const now = new Date().toISOString();
  const issueURL = 'https://github.com/example/project/issues/42';
  const issue = {
    repo: 'example/project', source: 'github_issues', github_issue_url: issueURL,
    started_at: now, updated_at: now, status: 'running', stage: 'agent',
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [
    { ...issue, request_id: 'workflow-issue', workflow_triggered: true },
    { ...issue, request_id: 'direct-issue', status: 'pending', stage: 'task' },
    { ...issue, request_id: 'workflow-review', source: 'prompt', github_issue_url: '',
      workflow_triggered: true, workflow: 'code-review', stage: 'review' },
  ]);

  const stepsFor = id => page.locator(`#task-list .task[data-request-id="${id}"] .task-progress-step`);
  const current = page.locator('.task-progress-step.current');
  const workflowSteps = stepsFor('workflow-issue');
  await workflowSteps.first().locator('svg.lucide-diagram-flow-vertical').waitFor();
  assert.match(await workflowSteps.first().getAttribute('title'), /^Workflow: done\./);
  assert.equal(await workflowSteps.nth(1).getAttribute('href'), issueURL);
  assert.equal(await workflowSteps.nth(1).getAttribute('aria-label'), 'Open issue on GitHub.');
  assert.match(await workflowSteps.and(current).getAttribute('title'), /^Agent Run: current\./);

  const directSteps = stepsFor('direct-issue');
  assert.equal(await directSteps.first().getAttribute('aria-current'), 'step');
  assert.match(await directSteps.first().getAttribute('aria-label'), /^GitHub issue: current\./);
  await directSteps.first().click();
  const directDetails = page.locator('#task-list .task[data-request-id="direct-issue"] .task-progress-details');
  assert.equal(await directDetails.getByRole('link', { name: 'Open issue on GitHub.' }).getAttribute('href'), issueURL);
  await page.keyboard.press('Escape');
  assert.match(await directSteps.nth(1).getAttribute('title'), /^Prepare: upcoming\./);

  const reviewSteps = stepsFor('workflow-review');
  await reviewSteps.first().locator('svg.lucide-diagram-flow-vertical').waitFor();
  assert.match(await reviewSteps.nth(1).getAttribute('title'), /^Review: done\./);
  await reviewSteps.nth(1).locator('svg.lucide-git-pull-request').waitFor();
  assert.match(await reviewSteps.and(current).getAttribute('title'), /^Code Review: current\./);
});

test('issue task shows a configured one-cycle review before and during its pass', async t => {
  const now = new Date().toISOString();
  const task = {
    request_id: 'issue-custom-review', source: 'github_issues', agent_harness: 'codex',
    prompt: 'Update navigation', repo: 'example/project', started_at: now, updated_at: now,
    status: 'running', stage: 'checks', pr_url: 'https://github.com/example/project/pull/10',
    logs: [{ stream: 'meta', text: 'task stage=config status=ok review_mode=custom review_total=1' }],
  };
  const { page } = await openPage(t, 'current-work', undefined, true, [task]);
  const card = page.locator('#task-list .task[data-request-id="issue-custom-review"]');
  await card.locator('.task-progress-step[title^="Review: upcoming"]').waitFor({ state: 'visible' });

  task.stage = 'review';
  task.logs.push({
    stream: 'meta',
    text: 'task stage=review status=start action=pass review_mode=custom pass=1 total=1 repo_dir=.',
  });
  await page.evaluate(task => render({ ...state.snapshot, tasks: [task] }), task);
  await card.locator('.task-progress-step.current[title^="Review (pass 1):"]').waitFor({ state: 'visible' });
});

test('issue task reuses review and fix markers as each pass starts', async t => {
  const now = new Date().toISOString();
  const task = {
    request_id: 'issue-review-cycle', source: 'github_issues', agent_harness: 'claude',
    prompt: 'Update navigation', repo: 'example/project', started_at: now, updated_at: now,
    status: 'running', stage: 'checks', pr_url: 'https://github.com/example/project/pull/10',
    logs: [{ stream: 'meta', text: 'task stage=config status=ok review_total=2' }],
  };
  let serverTasks = [task];
  const { page } = await openPage(t, 'current-work', { width: 320, height: 844 }, true, () => ({ tasks: serverTasks }));
  const card = page.locator('#task-list .task[data-request-id="issue-review-cycle"]');
  const current = card.locator('.task-progress-step.current');
  const reviewMarkers = card.locator('.task-progress-step[title^="Review"], .task-progress-step[title^="Fix Findings"]');
  const publish = () => page.evaluate(task => {
    render({ ...state.snapshot, tasks: [task] });
  }, task);
  const stage = async (name, log, label) => {
    task.stage = name;
    task.logs.push({ stream: 'meta', text: `task stage=${name} ${log}` });
    await publish();
    await card.locator(`.task-progress-step.current[title^="${label}:"]`).waitFor();
  };

  await card.locator('.task-progress-step[title^="Review: upcoming"]').waitFor();
  assert.equal(await reviewMarkers.count(), 1);
  const passNumbers = card.locator('.task-progress-step-pass');
  assert.deepEqual(await passNumbers.allTextContents(), []);
  await stage('merge_conflict', 'status=start action=detect head=original repo_dir=.', 'Resolve Merge Conflicts');
  await stage('claude', 'status=start mode=base_sync_conflict attempt=1 repo_dir=.', 'Resolve Merge Conflicts');
  assert.equal(await current.locator('img').getAttribute('src'), '/static/logos/claude-code.svg');
  await stage('merge_conflict', 'status=ok action=publish_repair head=repaired repo_dir=.', 'Resolve Merge Conflicts');
  await stage('checks', 'status=start repo_dir=.', 'Checks');
  await card.locator('.task-progress-step.done[title^="Resolve Merge Conflicts:"]').waitFor();

  await stage('review', 'status=start action=pass pass=1 repo_dir=.', 'Review (pass 1)');
  await current.locator('svg.lucide-clipboard-check').waitFor();
  await current.locator('.task-progress-step-pass').waitFor();
  assert.equal(await reviewMarkers.count(), 1);
  assert.deepEqual(await passNumbers.allTextContents(), ['1']);

  await stage('review_fix', 'status=start action=agent pass=1 repo_dir=.', 'Fix Findings (pass 1)');
  assert.equal(await current.locator('img').getAttribute('src'), '/static/logos/claude-code.svg');
  assert.equal(await reviewMarkers.count(), 2);
  await stage('review', 'status=warn action=check_pr_state pass=1 repo_dir=.', 'Fix Findings (pass 1)');
  await stage('review_checks', 'status=start action=verify pass=1 repo_dir=.', 'Review Checks (pass 1)');
  await stage('checks', 'status=running', 'Review Checks (pass 1)');
  await stage('checks', 'status=failed attempt=1 repo_dir=.', 'Review Checks (pass 1)');
  await stage('claude', 'status=start mode=remediation attempt=1 repo_dir=.', 'Fix Failed Checks (attempt 1)');
  assert.equal(await current.locator('img').getAttribute('src'), '/static/logos/claude-code.svg');
  assert.equal(await current.locator('.task-progress-step-pass').textContent(), '1');
  await stage('checks', 'status=start attempt=2 repo_dir=.', 'Review Checks (pass 1)');
  await current.locator('svg.lucide-shield-check').waitFor();
  await card.locator('.task-progress-step.done[title^="Fix Failed Checks (attempt 1):"]').waitFor();

  await stage('review', 'status=start action=pass pass=2 repo_dir=.', 'Review (pass 2)');
  assert.deepEqual(await passNumbers.allTextContents(), ['2', '1', '1', '1']);
  await card.locator('.task-progress-step.done[title^="Review Checks (pass 1):"]').waitFor();
  await stage('review_fix', 'status=start action=agent pass=2 repo_dir=.', 'Fix Findings (pass 2)');
  await stage('claude', 'status=running mode=review_fix attempt=2 repo_dir=.', 'Fix Findings (pass 2)');
  await stage('review_checks', 'status=start action=verify pass=2 repo_dir=.', 'Review Checks (pass 2)');
  await stage('claude', 'status=start mode=remediation attempt=1 repo_dir=.', 'Fix Failed Checks (attempt 1)');
  await stage('checks', 'status=start attempt=2 repo_dir=.', 'Review Checks (pass 2)');
  await stage('claude', 'status=start mode=remediation attempt=2 repo_dir=.', 'Fix Failed Checks (attempt 2)');
  assert.equal(await current.locator('.task-progress-step-pass').textContent(), '2');
  assert.equal(await card.locator('.task-progress-step[title^="Fix Failed Checks"]').count(), 1);
  await stage('checks', 'status=start attempt=3 repo_dir=.', 'Review Checks (pass 2)');
  const progress = card.locator('.task-progress');
  const scrollLeft = await progress.evaluate(node => {
    node.scrollLeft = 12;
    return node.scrollLeft;
  });
  assert.equal(scrollLeft, 12, 'user can scroll back to earlier steps');
  task.logs.push({ stream: 'stdout', text: 'More review output' });
  await publish();
  assert.equal(await progress.evaluate(node => node.scrollLeft), scrollLeft, 'live output preserves horizontal scroll');

  await stage('review', 'status=start action=pass pass=3 repo_dir=.', 'Review (pass 3)');
  assert.deepEqual(await reviewMarkers.evaluateAll(nodes => nodes.map(node => node.title.split(':')[0])), [
    'Review (pass 3)', 'Fix Findings (pass 2)', 'Review Checks (pass 2)',
  ]);
  assert.deepEqual(await passNumbers.allTextContents(), ['3', '2', '2', '2']);
  await current.locator('svg.lucide-clipboard-check').waitFor();
  assert.equal(await current.evaluate(node => {
    const marker = node.getBoundingClientRect();
    const track = node.closest('.task-progress').getBoundingClientRect();
    return marker.left >= track.left && marker.right <= track.right;
  }), true, 'a newly active step scrolls into view on a narrow screen');

  await stage('review', 'status=ok action=pass pass=3 findings=0 repo_dir=.', 'Review (pass 3)');
  await stage('git', 'status=start action=check_mergeability', 'Review (pass 3)');
  await stage('merge_conflict', 'status=start action=detect repo_dir=.', 'Resolve Merge Conflicts');
  await stage('claude', 'status=start mode=base_sync_conflict attempt=1 repo_dir=.', 'Resolve Merge Conflicts');
  assert.equal(await current.locator('img').getAttribute('src'), '/static/logos/claude-code.svg');
  assert.match(await reviewMarkers.first().getAttribute('title'), /^Review \(pass 3\): done/);
  await stage('git', 'status=start action=sync_base_commit repo_dir=.', 'Resolve Merge Conflicts');
  await stage('claude', 'status=start mode=remote_branch_sync_conflict attempt=1 repo_dir=.', 'Resolve Merge Conflicts');
  assert.equal(await card.locator('.task-progress-step[title^="Resolve Merge Conflicts:"]').count(), 2);

  task.status = 'completed';
  task.logs.push(...Array.from({ length: 510 }, () => ({ stream: 'stdout', text: 'Agent output' })));
  await publish();
  await page.locator('#task-history-toggle').click();
  await card.locator('.task-github-link').first().waitFor();
  serverTasks = [];
  await page.reload();
  await card.locator('.task-github-link').first().waitFor();
  const restored = await page.evaluate(id => {
    const savedTask = state.taskHistoryByID.get(id);
    const progress = renderTaskProgress(savedTask);
    return {
      active: progress.dataset.currentStepId,
      reviews: progress.querySelectorAll('.task-progress-step[title*="(pass "]').length,
      passNumbers: [...progress.querySelectorAll('.task-progress-step-pass')].map(node => node.textContent),
      conflictLogo: progress.querySelector('.task-progress-step.done[title^="Resolve Merge Conflicts:"] img')?.getAttribute('src'),
      remediations: progress.querySelectorAll('.task-progress-step.done[title^="Fix Failed Checks"]').length,
    };
  }, task.request_id);
  assert.deepEqual(restored, {
    active: 'finalize', reviews: 3, passNumbers: ['3', '2', '2', '2'],
    conflictLogo: '/static/logos/claude-code.svg', remediations: 1,
  });
});

test('multi-repository task highlights initial checks for the current repository', async t => {
  const now = new Date().toISOString();
  const task = {
    request_id: 'multi-repo-review', prompt: 'Update navigation', repo: 'example/project, example/other',
    agent_harness: 'codex',
    started_at: now, updated_at: now, status: 'running', stage: 'review_checks',
    pr_url: 'https://github.com/example/project/pull/10',
    logs: [
      { stream: 'meta', text: 'task stage=review status=start action=pass pass=1 repo_dir=first' },
      { stream: 'meta', text: 'task stage=review_fix status=start action=agent pass=1 repo_dir=first' },
      { stream: 'meta', text: 'task stage=review_checks status=start action=verify pass=1 repo_dir=first' },
    ],
  };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [task]);
  const card = page.locator('#task-list .task[data-request-id="multi-repo-review"]');
  const current = card.locator('.task-progress-step.current');
  const reviews = card.locator('.task-progress-step[title^="Review (pass 1):"]');
  const doneReviews = card.locator('.task-progress-step.done[title*="(pass 1):"]');
  await current.waitFor();
  assert.match(await current.getAttribute('title'), /^Review Checks \(pass 1\): current/);

  const publish = () => page.evaluate(task => render({ ...state.snapshot, tasks: [task] }), task);
  task.stage = 'codex';
  task.logs.push({ stream: 'meta', text: 'task stage=codex status=start mode=remediation attempt=1 repo_dir=first' });
  await publish();
  assert.match(await current.getAttribute('title'), /^Fix Failed Checks \(attempt 1\): current/);
  assert.equal(await current.locator('img').getAttribute('src'), '/static/logos/codex-cli.svg');

  task.stage = 'checks';
  task.pr_url = 'https://github.com/example/other/pull/10';
  task.logs.push({ stream: 'meta', text: 'task stage=checks status=start repo_dir=second' });
  await publish();
  assert.match(await current.getAttribute('title'), /^Checks: current/);
  assert.equal(await reviews.count(), 1);
  assert.equal(await doneReviews.count(), 3);

  task.logs.push({ stream: 'stdout', text: 'Waiting for checks' });
  await page.reload();
  assert.match(await current.getAttribute('title'), /^Checks: current/);
  assert.equal(await doneReviews.count(), 3);

  task.stage = 'review';
  task.logs.push({ stream: 'meta', text: 'task stage=review status=start action=pass pass=1 repo_dir=second' });
  await publish();
  assert.equal(await reviews.count(), 1);
  assert.match(await reviews.getAttribute('title'), /^Review \(pass 1\): current/);
  assert.equal(await doneReviews.count(), 2);
});

test('current work lists running tasks by oldest start time first', async t => {
  const now = Date.now();
  const tasks = [
    ['middle', 2, 0],
    ['newest', 1, 1],
    ['oldest', 3, 2],
  ].map(([id, startMinutesAgo, updateMinutesAgo]) => ({
    request_id: id, prompt: `Task ${id}`, repo: 'example/project', status: 'running',
    started_at: new Date(now - startMinutesAgo * 60_000).toISOString(),
    updated_at: new Date(now - updateMinutesAgo * 60_000).toISOString(),
  }));
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, tasks);
  const cards = page.locator('#task-list .task[data-request-id]');
  await cards.last().waitFor();
  assert.deepEqual(await cards.evaluateAll(nodes => nodes.map(node => node.dataset.requestId)), [
    'oldest', 'middle', 'newest',
  ]);
});

test('legacy issue prompts restore task actions and workflow links', async t => {
  const now = new Date().toISOString();
  const issueTask = (id, number, status) => ({
    request_id: id, repo: 'example/project', status, started_at: now, updated_at: now,
    prompt: `Complete GitHub issue example/project#${number}: Update navigation\n\nIssue URL: https://github.com/example/project/issues/${number}\nState: OPEN`,
  });
  const running = issueTask('legacy-running', 17, 'running');
  const saved = issueTask('local-legacy-history', 18, 'completed');
  saved.source = 'github_issues';
  saved.prompt = '#18: Update navigation\n\nIssue description\n\nComments:\n(No comments.)';
  const unrelated = issueTask('ordinary-history', 19, 'completed');
  unrelated.prompt = `Review this sample prompt:\n\n${unrelated.prompt}`;
  const lookalike = issueTask('lookalike-history', 20, 'completed');
  lookalike.prompt = lookalike.prompt.replace('github.com/', 'github.com.example/');
  const chat = { ...issueTask('local-chat-issue-prompt', 21, 'running'), source: 'chat' };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, [running, chat]);
  await page.evaluate(tasks => localStorage.setItem('hubui.taskHistory.v1', JSON.stringify(tasks)), [saved, unrelated, lookalike]);
  await page.reload();

  const runningCard = page.locator('#task-list .task[data-request-id="legacy-running"]');
  await runningCard.locator('.task-progress-step').first().click();
  const workflowLink = runningCard.locator('.task-progress-details').getByRole('link', { name: 'Open issue on GitHub.' });
  const actionLink = runningCard.locator('.task-footer').getByRole('link', { name: 'Open issue on GitHub.' });
  for (const link of [workflowLink, actionLink]) {
    assert.equal(await link.getAttribute('href'), 'https://github.com/example/project/issues/17');
  }
  await page.keyboard.press('Escape');

  const chatCard = page.locator('#task-list .task[data-request-id="local-chat-issue-prompt"]');
  await chatCard.locator('.task-progress-step').first().waitFor();
  assert.equal(await chatCard.locator('.task-progress-step').first().locator('svg.lucide-message-circle').isVisible(), true);
  assert.equal(await chatCard.getByRole('link', { name: 'Open issue on GitHub.' }).count(), 0);

  await page.locator('#task-history-toggle').click();
  const savedCard = page.locator('#task-list .task[data-request-id="local-legacy-history"]');
  const savedLink = savedCard.getByRole('link', { name: 'Open issue on GitHub.' });
  assert.equal(await savedLink.getAttribute('href'), 'https://github.com/example/project/issues/18');
  for (const id of ['ordinary-history', 'lookalike-history']) {
    const card = page.locator(`#task-list .task[data-request-id="${id}"]`);
    await card.waitFor();
    assert.equal(await card.getByRole('link', { name: 'Open issue on GitHub.' }).count(), 0);
  }
});

test('task history picks up a verified manual PR after the task expires', async t => {
  const requestID = 'expired-issue-task';
  const prURL = 'https://github.com/example/project/pull/42';
  const completedAt = new Date(Date.now() - 15 * 60_000).toISOString();
  const verifiedPR = { url: prURL, title: 'Manually opened PR', verified_at: new Date().toISOString() };
  let snapshot = { tasks: [{
    request_id: requestID, prompt: 'Original prompt', repo: 'example/project',
    status: 'error', started_at: completedAt, updated_at: completedAt, issue_title: 'Original issue title',
  }] };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, () => snapshot);
  await page.waitForFunction(id => JSON.parse(localStorage.getItem('hubui.taskHistory.v1') || '[]')
    .some(task => task.request_id === id), requestID);

  snapshot = { tasks: [], verified_task_prs: { [requestID]: verifiedPR, 'unknown-task': verifiedPR } };
  await page.reload();
  await page.locator('#task-history-toggle').click();
  const task = page.locator(`#task-list .task[data-request-id="${requestID}"]`);
  await task.getByText(verifiedPR.title, { exact: true }).waitFor();
  assert.equal(await task.locator('.task-github-link').getAttribute('href'), prURL);
  assert.equal(await page.locator('#task-list .task[data-request-id="unknown-task"]').count(), 0);
  const saved = await page.evaluate(id => JSON.parse(localStorage.getItem('hubui.taskHistory.v1'))
    .find(task => task.request_id === id), requestID);
  assert.equal(saved.history_completed_at, completedAt);
  assert.equal(saved.prompt, 'Original prompt');
  assert.equal(saved.pr_title_updated_at, verifiedPR.verified_at);
});

test('task history keeps a renamed PR title when the live task expires', async t => {
  const requestID = 'renamed-pr-task';
  const prURL = 'https://github.com/example/project/pull/42';
  const now = Date.now();
  const completedAt = new Date(now - 15 * 60_000).toISOString();
  const renamedAt = new Date(now - 60_000).toISOString();
  const verifiedPR = { url: prURL, title: 'Original PR title', verified_at: new Date(now - 120_000).toISOString() };
  let snapshot = { tasks: [{
    request_id: requestID, prompt: 'Original prompt', repo: 'example/project',
    status: 'completed', started_at: completedAt, updated_at: completedAt,
    pr_url: prURL, pr_title_url: prURL, pr_title: 'Renamed PR title', pr_title_updated_at: renamedAt,
  }] };
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, () => snapshot);
  await page.waitForFunction(id => JSON.parse(localStorage.getItem('hubui.taskHistory.v1') || '[]')
    .some(task => task.request_id === id && task.pr_title === 'Renamed PR title'), requestID);

  snapshot = { tasks: [], verified_task_prs: { [requestID]: verifiedPR } };
  await page.reload();
  await page.locator('#task-history-toggle').click();
  const task = page.locator(`#task-list .task[data-request-id="${requestID}"]`);
  assert.equal(await task.locator('.task-id').textContent(), 'Renamed PR title');
  assert.equal(await task.locator('.task-github-link').getAttribute('href'), prURL);
});

for (const { name, trackedPR, titledPR, expectedTitle } of [
  { name: 'different PR', trackedPR: 42, titledPR: 42, expectedTitle: 'Archived PR title' },
  { name: 'tracked PR with a different card PR', trackedPR: 43, titledPR: 42, expectedTitle: 'Archived PR title' },
  { name: 'card PR with a different tracked PR', trackedPR: 42, titledPR: 43, expectedTitle: 'Archived PR title' },
  { name: 'same PR', trackedPR: 43, titledPR: 43, expectedTitle: 'Verified PR title' },
]) {
  test(`task history after recovery verifies ${name}`, async t => {
    const requestID = 'archived-issue-task';
    const prURL = number => `https://github.com/example/project/pull/${number}`;
    const completedAt = new Date(Date.now() - 15 * 60_000).toISOString();
    const verifiedPR = { url: prURL(43), title: 'Verified PR title', verified_at: new Date().toISOString() };
    let snapshot = { tasks: [{
      request_id: requestID, prompt: 'Original prompt', repo: 'example/project',
      status: 'merged', started_at: completedAt, updated_at: completedAt,
      pr_url: prURL(trackedPR), pr_title_url: prURL(titledPR),
      pr_title: 'Archived PR title', pr_title_updated_at: completedAt,
    }] };
    const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, () => snapshot);
    await page.waitForFunction(id => JSON.parse(localStorage.getItem('hubui.taskHistory.v1') || '[]')
      .some(task => task.request_id === id), requestID);

    snapshot = { tasks: [], verified_task_prs: { [requestID]: verifiedPR } };
    await page.reload();
    await page.locator('#task-history-toggle').click();
    const task = page.locator(`#task-list .task[data-request-id="${requestID}"]`);
    assert.equal(await task.locator('.task-id').textContent(), expectedTitle);
    assert.equal(await task.locator('.task-github-link').getAttribute('href'), prURL(titledPR));
    const savedPRURL = await page.evaluate(id => JSON.parse(localStorage.getItem('hubui.taskHistory.v1'))
      .find(task => task.request_id === id).pr_url, requestID);
    assert.equal(savedPRURL, prURL(trackedPR));
  });
}

for (const viewport of [{ width: 430, height: 932 }, { width: 932, height: 430 }]) {
  test(`Enter adds a newline to the Studio prompt without submitting on mobile ${viewport.width}×${viewport.height}`, async t => {
    const { page, writes } = await openPage(t, 'studio', viewport);
    const prompt = page.locator('#builder-prompt-input');
    await prompt.fill('First line');
    await prompt.press('Enter');
    await prompt.type('Second line');
    assert.equal(await prompt.inputValue(), 'First line\nSecond line');
    assert.deepEqual(writes, [], 'mobile Enter must not start a run');
  });
}

test('More supports Escape, outside dismissal, settings and resizing back to desktop', async t => {
  const { page } = await openPage(t, 'current-work');
  const more = page.locator('#mobile-dock-more');
  await more.tap();
  await page.keyboard.press('Escape');
  assert.equal(await more.getAttribute('aria-expanded'), 'false');
  assert.equal(await more.evaluate(node => document.activeElement === node), true);
  await more.tap();
  await page.locator('#task-panel-title').tap();
  assert.equal(await more.getAttribute('aria-expanded'), 'false');
  await more.tap();
  await page.locator('#settings-open').tap();
  await page.locator('#settings-gate:not(.hidden)').waitFor();
  await page.locator('#review-settings-close').tap();
  await page.setViewportSize({ width: 1280, height: 900 });
  assert.equal(await more.isVisible(), false);
  assert.equal(await page.locator('#mobile-dock-secondary').evaluate(node => node.inert), false);
  assert.equal(await page.locator('#prompt-mode-json').isVisible(), true);
  await page.locator('#prompt-mode-json').click();
  await page.waitForFunction(() => document.body.dataset.promptMode === 'json');
});

for (const viewport of [{ width: 430, height: 932 }, { width: 932, height: 430 }]) {
  test(`repository navigation ${viewport.width}: scroll, paginate, search and open an entry`, async t => {
    const { page, writes } = await openPage(t, 'chat', viewport);
    const cards = page.locator('#chat-repo-grid .chat-repo-card');
    await cards.last().waitFor();
    await assertFits(page);
    const overlaps = await cards.evaluateAll(nodes => nodes.slice(1).some((node, index) => {
      const previous = nodes[index].getBoundingClientRect(), current = node.getBoundingClientRect();
      return current.top < previous.bottom - 1 && current.left < previous.right - 1;
    }));
    assert.equal(overlaps, false, 'repository cards must not overlap the open chat');
    await cards.last().scrollIntoViewIfNeeded();
    assert.ok(await page.locator('#chat-repo-grid').evaluate(node => node.scrollTop > 0));
    const next = page.getByRole('button', { name: 'Next', exact: true });
    const nextBox = await next.boundingBox(), dock = await page.locator('.page-bottom-dock').boundingBox();
    assert.ok(nextBox.y >= 0 && nextBox.y + nextBox.height <= dock.y, 'pagination stays above navigation');
    await next.tap();
    assert.match(await page.locator('.chat-repo-page-label').textContent(), /Page 2 of/);
    await page.locator('#chat-repo-search').fill('project-40');
    await page.waitForFunction(() => document.querySelectorAll('#chat-repo-grid .chat-repo-card').length === 1);
    const result = cards.first();
    assert.match(await result.textContent(), /project-40/);
    await result.tap();
    await page.waitForFunction(() => document.querySelector('#chat-repo-grid .chat-repo-card')?.getAttribute('aria-expanded') === 'true');
    await page.locator('.chat-repo-prompt:visible').fill('A draft typed on a phone');
    assert.deepEqual(writes, [], 'browsing and drafting never starts a run');
  });
}

for (const viewport of [{width:1440,height:1000},{width:1024,height:768}]) {
 test(`Studio prompt fills available space with padded edges at ${viewport.width}×${viewport.height}`, async t => {
  const {page}=await openPage(t,'studio',viewport,false);
  const prompt=page.locator('#builder-prompt-input');
  const geometry=async()=>page.evaluate(()=>{
   const input=document.getElementById('builder-prompt-input'), box=input.getBoundingClientRect();
   const panel=document.getElementById('prompt-builder-panel').getBoundingClientRect();
   const actions=document.querySelector('.prompt-actions').getBoundingClientRect();
   const form=document.getElementById('local-prompt-form').getBoundingClientRect();
   const style=getComputedStyle(input);
   return {height:box.height,gap:actions.top-box.bottom,left:box.left-form.left,right:form.right-box.right,panelGap:panel.bottom-box.bottom,padding:parseFloat(style.paddingTop),scrolls:input.scrollHeight>input.clientHeight,actionsBottom:actions.bottom,viewport:innerHeight};
  });
  const before=await geometry();
  assert.ok(before.height>250,JSON.stringify(before));
  assert.ok(Math.abs(before.panelGap)<2,JSON.stringify(before));
  assert.ok(before.gap>=6&&before.gap<=20,JSON.stringify(before));
  assert.ok(before.left>=10&&before.left<=16&&before.right>=10&&before.right<=16,JSON.stringify(before));
  assert.ok(before.padding>=10);assert.ok(before.actionsBottom<before.viewport);
  await prompt.fill(Array.from({length:150},(_,i)=>`Prompt line ${i}`).join('\n'));
  const after=await geometry();assert.ok(Math.abs(after.height-before.height)<2,JSON.stringify({before,after}));assert.equal(after.scrolls,true);
  await page.setViewportSize({width:viewport.width,height:viewport.height+160});
  await page.waitForFunction(h=>document.getElementById('builder-prompt-input').getBoundingClientRect().height>h+140,before.height);
 });
}

for (const viewport of [{width:1440,height:1000},{width:1024,height:768}]) {
 test(`Library tasks occupy remaining Studio space without a spacer at ${viewport.width}×${viewport.height}`, async t => {
  const {page}=await openPage(t,'studio-library',viewport,false);
  await page.locator('#library-task-list > *').first().waitFor();
  const geometry=async()=>page.evaluate(()=>{
   const panel=document.getElementById('prompt-library-panel');
   const copy=panel.querySelector('.prompt-field-copy').getBoundingClientRect();
   const tasks=panel.querySelector('.prompt-field-task-list').getBoundingClientRect();
   const list=document.getElementById('library-task-list').getBoundingClientRect();
   const actions=document.querySelector('.prompt-actions').getBoundingClientRect();
   return {gap:tasks.top-copy.bottom,height:list.height,bottomGap:actions.top-list.bottom,scrollable:document.getElementById('library-task-list').scrollHeight>list.height};
  });
  const before=await geometry();
  assert.ok(before.gap>=6&&before.gap<=16,JSON.stringify(before));
  assert.ok(before.height>180,JSON.stringify(before));
  assert.ok(before.bottomGap>=6&&before.bottomGap<=32,JSON.stringify(before));
  assert.equal(before.scrollable,true);
  await page.setViewportSize({width:viewport.width,height:viewport.height+160});
  await page.waitForFunction(h=>document.getElementById('library-task-list').getBoundingClientRect().height>h+140,before.height);
  assert.ok((await geometry()).gap<=16);
 });
}

test('Studio keeps Current Work visible during review recovery', {
  skip: !process.env.HARNESS_TEST_RECOVERY_SNAPSHOTS,
}, async t => {
  const snapshots = JSON.parse(readFileSync(process.env.HARNESS_TEST_RECOVERY_SNAPSHOTS, 'utf8'));
  const [initial, barrier, waiting, reserving, queued, retry, merged] = snapshots;
  const issue = initial.tasks[0];
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 900 }, false, initial.tasks);
  const cards = page.locator('#task-list .task');
  const card = cards.locator(`xpath=self::*[@data-task-id="${issue.task_id}"]`);
  const output = page.locator('#task-fullscreen');
  await card.locator('.task-output-toggle').click();
  const history = output.locator('#task-fullscreen-attempt-history');
  const update = snapshot => page.evaluate(snapshot => {
    render({ ...state.snapshot, tasks: snapshot.tasks }, true);
  }, snapshot);
  const assertActive = async () => {
    assert.equal(await cards.count(), 1);
    assert.equal(await card.getByRole('link', { name: 'Open pull request on GitHub.' }).getAttribute('href'), issue.pr_url);
    assert.equal(await output.getAttribute('aria-hidden'), 'false');
    assert.equal(await page.evaluate(() => state.selectedTaskId), issue.request_id);
    assert.equal(await page.evaluate(() => completedTasks(state.snapshot).length), 0);
  };
  await assertActive();
  await update(barrier);
  await assertActive();
  await history.getByText('Attempt history (1)', { exact: true }).click();
  await history.getByText(/waiting for pull request metadata/).waitFor();
  await update(waiting);
  await card.getByRole('button', { name: 'Status: Waiting for review on the current head.' }).waitFor({ state: 'attached' });
  await assertActive();
  for (const snapshot of [reserving, queued, retry]) {
    await update(snapshot);
    await assertActive();
  }
  await output.locator('#task-fullscreen-terminal').getByText(/Original task output/).waitFor();
  await history.getByText(/waiting for pull request metadata/).waitFor();
  await output.locator('#task-fullscreen-close').click();
  await update(merged);
  await card.waitFor({ state: 'hidden' });
  await page.locator('#task-history-toggle').click();
  await card.getByRole('img', { name: 'Status: Merged.' }).waitFor();
  assert.equal(await cards.count(), 1);
});

test('Studio keeps issue retries and completion under one task', async t => {
  const now = new Date().toISOString();
  const first = {
    task_id: 'issue-workflow-42', request_id: 'issue-first', issue_title: 'Update issue implementation',
    workflow_name: 'Issue delivery', issue_planning_status: 'In review',
    github_issue_url: 'https://github.com/example/project/issues/42',
    pr_url: 'https://github.com/example/project/pull/43', repo: 'example/project',
    started_at: now, updated_at: now, status: 'error', issue_state: 'blocked', can_rerun: true,
    error: 'Pull request head changed', issue_attempts: [{
      number: 1, request_id: 'issue-first', status: 'review_pending', stage: 'review',
      error: 'Pull request head changed',
    }],
  };
  const { page } = await openPage(t, 'current-work', { width: 430, height: 932 }, true, [first]);
  const cards = page.locator('#task-list .task');
  const task = cards.locator('xpath=self::*[@data-task-id="issue-workflow-42"]');
  await task.getByRole('img', { name: 'Status: Blocked.' }).waitFor();
  await task.getByRole('button', { name: 'Retry task' }).waitFor();
  assert.equal(await task.getByText(/Pull request head changed/).count(), 0);

  const update = changes => page.evaluate(next => {
    render({ ...state.snapshot, tasks: [next] });
  }, { ...first, ...changes });
  const blocker = 'Reopen the existing pull request before using Recover / retry.';
  await update({ issue_pr_recovery_blocker: blocker, can_rerun: false, error: blocker });
  const blocked = task.getByRole('button', { name: 'Status: Blocked.' });
  await blocked.waitFor();
  await expect(task.getByText(blocker)).toBeHidden();
  await blocked.tap();
  await expect(task.locator('.task-progress-details').getByText(blocker)).toBeVisible();
  await blocked.tap();
  await expect(task.getByText(blocker)).toBeHidden();
  await task.getByRole('link', { name: 'Open pull request on GitHub.' }).waitFor();
  assert.equal(await task.getByRole('button', { name: 'Retry task' }).count(), 0);

  await task.locator('.task-output-toggle').click();
  const result = page.locator('#task-fullscreen-result');
  const consoleBlocked = result.getByRole('button', { name: 'Status: Blocked.' });
  await expect(result.getByText(blocker)).toBeHidden();
  await consoleBlocked.focus();
  await page.keyboard.press('Enter');
  await expect(result.locator('.task-progress-details').getByText(blocker)).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(result.getByText(blocker)).toBeHidden();
  await page.locator('#task-fullscreen-close').click();

  await update({});
  await task.getByRole('button', { name: 'Retry task' }).waitFor();
  await expect(task.getByText(blocker)).toHaveCount(0);
  await update({ status: 'paused', issue_state: 'paused', error: '', can_rerun: false });
  await task.getByRole('img', { name: 'Status: Paused.' }).locator('svg.lucide-pause').waitFor();
  await task.locator('.task-output-toggle').click();
  await result.getByRole('img', { name: 'Status: Paused.' }).locator('svg.lucide-pause').waitFor();
  await page.locator('#task-fullscreen-close').click();
  const attempts = [...first.issue_attempts, {
    number: 2, request_id: 'issue-retry', status: 'running', stage: 'review', stages: ['checks', 'review', 'pr_verification', 'review'],
  }];
  await update({ status: 'queued', issue_state: 'awaiting_review' });
  await task.getByRole('button', { name: 'Status: Waiting for review on the current head.' }).waitFor();
  for (const review_gate of [
    'Waiting for the trusted review policy check on the current pull request head',
    'Waiting for human approval',
    'Waiting for unresolved review threads',
  ]) {
    await update({ status: 'queued', issue_state: 'waiting', review_gate });
    const label = `Status: ${review_gate}.`;
    await task.getByRole('button', { name: label }).waitFor();
    assert.equal(await task.getByText(label, { exact: true }).isVisible(), false);
  }
  await update({
    status: 'queued', issue_state: 'checks_pending', error: '',
    issue_attempts: [{
      number: 1, status: 'checks_pending', stage: 'checks_pending',
      stages: ['checks', 'checks_pending'],
    }],
  });
  await task.getByRole('button', { name: 'Status: Waiting for GitHub checks.' }).waitFor();
  await update({
    request_id: 'issue-retry', status: 'queued', issue_state: 'retry_wait', error: 'GitHub checks unavailable',
    retry_at: new Date(Date.now() + 60_000).toISOString(), issue_attempts: attempts,
  });
  await task.getByRole('button', { name: 'Status: Waiting to retry.' }).waitFor();
  assert.equal(await task.getByText(/GitHub checks unavailable|Retry after|Attempt history/).count(), 0);
  assert.equal(await cards.count(), 1);
  assert.equal(await task.locator('.task-top-actions').getByRole('link', { name: 'Open pull request on GitHub.' }).getAttribute('href'), first.pr_url);

  await update({
    request_id: 'issue-retry', status: 'merged', issue_state: 'merged',
    error: '', can_rerun: false, issue_attempts: [
      attempts[0], { ...attempts[1], status: 'error', error: 'Pull request merged before draft verification passed' },
    ],
  });
  await task.waitFor({ state: 'hidden' });
  await page.locator('#task-history-toggle').click();
  await task.getByRole('img', { name: 'Status: Merged.' }).waitFor();
  assert.equal(await task.getByRole('button', { name: /rerun|re-run|retry|resume|recover/i }).count(), 0);
  assert.equal(await task.getByText(/Pull request merged before draft verification passed/).count(), 0);
  assert.equal(await cards.count(), 1);
  assert.equal(await task.getByRole('link', { name: 'Open issue on GitHub.' }).getAttribute('href'), first.github_issue_url);

  await task.locator('.task-output-toggle').click();
  const history = page.locator('#task-fullscreen-attempt-history');
  const verification = history.getByText(/Pull request merged before draft verification passed/);
  assert.equal(await verification.isVisible(), false);
  await history.getByText('Attempt history (2)', { exact: true }).click();
  await verification.waitFor();
});

test('Studio keeps restored issue history bounded and folds cached attempts into the current card', async t => {
  const now = new Date().toISOString();
  const expired = new Date(Date.now() - 2 * 60 * 60 * 1000).toISOString();
  const issueTask = (id, status, issue_state, updated_at = now) => ({
    task_id: `issue-${id}`, request_id: id, issue_title: `Issue ${id}`, status, issue_state,
    started_at: updated_at, updated_at,
    issue_attempts: [{ number: 1, request_id: id, status }],
  });
  const first = {
    ...issueTask('first', 'error', 'blocked'), task_id: 'issue-delivery',
    logs: [{ stream: 'stdout', text: 'First attempt output' }],
  };
  const successor = {
    ...issueTask('retry', 'queued', 'retry_wait'), task_id: first.task_id, controls: { stop: true },
    issue_attempts: [...first.issue_attempts, { number: 2, request_id: 'retry', status: 'queued' }],
  };
  const running = issueTask('active', 'running', 'running_agent', expired);
  const blocked = { ...issueTask('blocked', 'error', 'blocked', expired), can_rerun: true };
  const merged = {
    ...issueTask('merged', 'queued', 'merged_unverified'), can_rerun: true, controls: { stop: true },
    review_gate: 'Stale review gate', issue_attempts: [{ number: 1, status: 'review_pending' }],
  };
  const oldMerge = { ...issueTask('expired', 'merged', 'merged'), history_completed_at: expired };
  const recent = Array.from({ length: 26 }, (_, i) =>
    issueTask(`closed-${i}`, 'completed', 'fulfilled', new Date(Date.now() - 60_000 - i).toISOString()));
  let tasks = [successor, running, blocked, merged, oldMerge, ...recent];
  const { page } = await openPage(t, 'current-work', { width: 430, height: 932 }, true, () => ({ tasks }));
  await page.addInitScript(cached => {
    if (sessionStorage.getItem('issue-history-fixture-loaded')) return;
    sessionStorage.setItem('issue-history-fixture-loaded', '1');
    localStorage.setItem('hubui.taskHistory.v1', JSON.stringify(cached));
  }, [
    first,
    { ...first, request_id: 'legacy-predecessor', task_id: 'issue-active', issue_attempts: [] },
    { ...oldMerge, history_completed_at: now },
  ]);
  await page.reload();

  const cards = page.locator('#task-list .task');
  const card = id => cards.locator(`xpath=self::*[@data-request-id="${id}"]`);
  await card('retry').getByRole('button', { name: 'Stop task' }).waitFor();
  await card('blocked').getByRole('button', { name: 'Retry task' }).waitFor();
  assert.deepEqual(await cards.evaluateAll(nodes => nodes.map(node => node.dataset.requestId).sort()),
    ['active', 'blocked', 'retry']);

  await page.locator('#task-history-toggle').click();
  await card('merged').getByRole('img', { name: 'Status: Merged.' }).waitFor();
  assert.equal(await card('merged').getByText('Stale review gate').isVisible(), false);
  assert.equal(await card('merged').getByRole('button', { name: /stop|retry/i }).count(), 0);
  assert.equal(await cards.count(), 28, '25 terminal cards plus three recoverable cards');
  for (const absent of ['first', 'legacy-predecessor', 'expired']) {
    assert.equal(await card(absent).count(), 0);
  }
  const checkAttemptOutput = async () => {
    await card('retry').locator('.task-output-toggle').click();
    const history = page.locator('#task-fullscreen-attempt-history');
    await history.getByText('Attempt history (2)', { exact: true }).click();
    await history.getByText('Attempt 1 output', { exact: true }).click();
    await history.getByText('[stdout] First attempt output', { exact: true }).waitFor();
    await page.locator('#task-fullscreen-close').click();
  };
  await checkAttemptOutput();

  await page.reload();
  await card('retry').getByRole('button', { name: 'Stop task' }).waitFor();
  assert.equal(await card('first').count(), 0);
  await checkAttemptOutput();

  tasks = [{ ...successor, status: 'merged', issue_state: 'merged' }];
  await page.evaluate(tasks => render({ ...state.snapshot, tasks }), tasks);
  await card('retry').getByRole('img', { name: 'Status: Merged.' }).waitFor();
  await page.waitForFunction(() => JSON.parse(localStorage.getItem('hubui.taskHistory.v1') || '[]')
    .some(task => task.request_id === 'retry' && task.issue_attempts[0].logs?.length));
  await page.reload();
  await checkAttemptOutput();
});

test('Studio shows pending draft verification on the same issue task', async t => {
  const now = new Date().toISOString();
  const head = '1234567890abcdef1234567890abcdef12345678';
  const first = {
    task_id: 'issue-verification', request_id: 'issue-run', issue_title: 'Update issue implementation',
    repo: 'example/project', base_branch: 'main', branch: 'agent00-issue-42',
    status: 'running', stage: 'pr_verification', stage_status: 'waiting',
    execution_state: 'polling_github', issue_state: 'polling_github', controls: { pause: true, stop: true },
    started_at: now, updated_at: now,
    github_issue_url: 'https://github.com/example/project/issues/42',
    pr_url: 'https://github.com/example/project/pull/43',
    issue_attempts: [{ number: 1, request_id: 'issue-run', status: 'running', stage: 'pr_verification' }],
  };
  const waitLog = refreshed => ({
    stream: 'meta', time: refreshed,
    text: `task request_id=issue-run stage=pr_verification status=waiting action=wait_for_reviewed_head_evidence reviewed_head="${head}" pending_checks="Web and browser tests" last_github_refresh="${refreshed}"`,
  });
  const { page } = await openPage(t, 'current-work', { width: 1280, height: 844 }, true, [
    { ...first, status: 'pending', logs: [waitLog('2026-11-26T16:00:00Z')] },
  ]);
  const cards = page.locator('#task-list .task');
  const task = cards.locator('xpath=self::*[@data-task-id="issue-verification"]');
  const progress = task.locator('.task-progress[data-current-step-id="pr_verification"]');
  const current = progress.getByRole('button', { name: /Waiting for GitHub checks: Web and browser tests/ });
  const details = progress.locator('.task-progress-details');
  await current.waitFor();
  assert.equal(await progress.evaluate(strip => strip.scrollLeft), 0);
  await page.setViewportSize({ width: 320, height: 844 });
  await page.waitForFunction(() => {
    const strip = document.querySelector('#task-list .task[data-task-id="issue-verification"] .task-progress');
    const marker = strip.querySelector('.current');
    const bounds = strip.getBoundingClientRect();
    const step = marker.getBoundingClientRect();
    return strip.scrollWidth > strip.clientWidth && step.left >= bounds.left && step.right <= bounds.right;
  });
  assert.equal(await details.isVisible(), false);
  await progress.locator('.current img[src="/static/logos/github.svg"]').waitFor();
  await current.tap();
  await details.getByText(new RegExp(`Reviewed head: ${head}.*Last GitHub refresh: 2026-11-26T16:00:00Z`)).waitFor();
  await current.tap();
  await details.waitFor({ state: 'hidden' });
  await current.focus();
  await page.keyboard.press('Enter');
  await details.waitFor();

  const update = changes => page.evaluate(next => {
    const snapshot = { ...state.snapshot, tasks: [next] };
    if (observeTaskSnapshot(snapshot)) render(snapshot);
  }, { ...first, ...changes });
  await update({ logs: [waitLog('2026-11-26T16:00:00Z'), waitLog('2026-11-26T16:00:10Z')] });
  await details.getByText(/Last GitHub refresh: 2026-11-26T16:00:10Z/).waitFor();
  assert.equal(await current.evaluate(node => node === document.activeElement), true);
  await page.keyboard.press('Escape');
  await details.waitFor({ state: 'hidden' });
  await task.locator('.task-progress.is-running').waitFor();
  await task.getByRole('button', { name: 'Pause task' }).waitFor();
  assert.equal(await task.getByRole('button', { name: /^(Force start|Run) task$/ }).count(), 0);
  assert.equal(await cards.count(), 1);

  await update({
    stage: 'checks', logs: [{
      stream: 'meta', time: now,
      text: 'task request_id=issue-run stage=checks status=waiting action=wait_for_github_checks pending_checks="Build and Go tests" last_github_refresh="2026-11-26T16:00:20Z"',
    }],
  });
  const checks = task.locator('.task-progress[data-current-step-id="checks"]');
  await checks.locator('.current img[src="/static/logos/github.svg"]').waitFor();
  await checks.getByRole('button', { name: /Waiting for GitHub checks: Build and Go tests.*Last GitHub refresh: 2026-11-26T16:00:20Z/ }).waitFor();

  await update({
    status: 'pending', stage: 'checks', stage_status: 'waiting_workspace',
    issue_state: 'queued', execution_state: 'queued',
    controls: { pause: true, stop: true, force_run: true },
    logs: [{ stream: 'meta', time: now, text: 'task status=queued request_id=issue-run reason=disk_space' }],
  });
  const diskWait = checks.getByRole('button', { name: /Waiting for workspace disk space/ });
  await diskWait.tap();
  await checks.locator('.task-progress-details').getByText(/Waiting for workspace disk space/).waitFor();
  await diskWait.tap();
  await task.getByRole('button', { name: 'Force start task' }).waitFor();
  await checks.locator('.current svg.lucide-clock-3').waitFor();

  await update({
    status: 'pending', execution_state: 'waiting_for_codex_session',
    issue_state: 'waiting_for_codex_session', pr_url: '',
    review_policy: { name: 'Default execution', complexity: 'easy', fix_passes: 1 },
    complexity: 'easy',
  });
  await progress.getByRole('button', { name: /Waiting for Codex Session/ }).waitFor();
  await progress.locator('.current svg.lucide-clock-3').waitFor();
  await task.getByText('Default execution · Easy reviewer · 1 fix pass').waitFor();
  await task.getByRole('button', { name: 'Task runtime details' }).waitFor();
  assert.equal(await task.getByText(/Waiting for Codex Session/).isVisible(), false);
  assert.equal(await task.getByText('View issue', { exact: true }).count(), 0);
  const issueLink = task.locator('.task-footer').getByRole('link', { name: 'Open issue on GitHub.' });
  assert.equal(await issueLink.getAttribute('href'), first.github_issue_url);
  assert.equal(await progress.evaluate(node => node.classList.contains('is-running')), false);

  await update({
    status: 'running', execution_state: 'running_agent', issue_state: 'running_agent',
    stage_status: 'start',
  });
  await progress.and(page.locator('.is-running')).waitFor();
  await progress.getByRole('button', { name: /Agent running/ }).waitFor();
  assert.equal(await task.getByText(/Waiting for Codex Session/).count(), 0);
  assert.equal(await task.getByText('Agent running', { exact: true }).count(), 0);

  await update({
    status: 'merged', stage: 'finalize', stage_status: 'ok', issue_state: 'fulfilled',
    issue_attempts: [{ ...first.issue_attempts[0], status: 'completed' }],
  });
  await page.locator('#task-history-toggle').click();
  await task.and(page.locator('.task-merged')).waitFor();
  assert.equal(await task.getByText('Merged', { exact: true }).count(), 0);
  assert.equal(await cards.count(), 1);
});
