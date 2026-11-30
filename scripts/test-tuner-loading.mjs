// Use the released UI and real catalogue endpoints. Intercept only the requests
// whose timing or failure is part of the case under test.
import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
const require = createRequire(import.meta.url);
const {chromium} = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const admin = process.argv[2];
const browser = await chromium.launch({executablePath: process.env.CHROMIUM_PATH || undefined});
try {
  const page = await browser.newPage({httpCredentials: {username: 'admin', password: 'admin'}});
  const uncaught = [];
  page.on('pageerror', error => uncaught.push(error.message));
  page.setDefaultTimeout(18000);
  const go = hash => page.evaluate(value => { location.hash = value; }, hash);
  const title = page.locator('#tuners-title');
  const directory = page.locator('#tuner-directory');
  const status = page.locator('#tuner-load-state');
  async function settled() {
    await status.waitFor({state: 'hidden'});
    const label = await page.locator('#output-tuners').evaluate(node => getComputedStyle(node, '::before').content);
    assert.ok(['none', 'normal', '""'].includes(label), 'Unexpected tuner placeholder: ' + label);
  }

  await page.goto(admin + '/admin#output');
  await page.getByText('No tuners configured. Add a preset below to begin.', {exact: true}).waitFor();
  await settled();
  const presets = await (await page.request.get(admin + '/api/presets')).json();
  const saved = [];
  for (const preset of presets.slice(0, 2)) {
    const response = await page.request.post(admin + '/api/profiles', {
      headers: {'X-Antennarr-Request': '1'}, data: {preset_id: preset.id}
    });
    assert.ok(response.ok(), 'Add tuner returned ' + response.status());
    saved.push(await response.json());
  }
  const [first, second] = saved;
  const link = profile => directory.locator('a').filter({hasText: profile.name});
  await page.reload();
  await link(first).waitFor();
  await link(second).waitFor();
  await settled();

  // The normal dashboard poll must recover without a click, hash change, or reload.
  const firstChannels = '**/api/channels?profile_id=' + encodeURIComponent(first.id);
  await page.route(firstChannels, route => route.fulfill({status: 503, body: 'Temporarily unavailable'}), {times: 1});
  await link(first).click();
  await status.filter({hasText: 'Unable to load this lineup. Retrying shortly.'}).waitFor();
  assert.equal(await page.locator('#tuner-view').isVisible(), false);
  await title.filter({hasText: first.name}).waitFor();
  await page.getByRole('checkbox', {name: 'Enable ' + first.name, exact: true}).waitFor();
  await settled();

  // A late successful response for the first tuner must not overwrite the second.
  await go('output');
  await link(first).waitFor();
  let releaseFirst;
  const gate = new Promise(resolve => { releaseFirst = resolve; });
  await page.route(firstChannels, async route => { await gate; await route.continue(); }, {times: 1});
  const pending = page.waitForRequest(firstChannels);
  const late = page.waitForResponse(firstChannels);
  await link(first).click();
  await pending;
  try {
    assert.equal(await status.isVisible(), true);
    await go('output?tuner=' + encodeURIComponent(second.id));
    await title.filter({hasText: second.name}).waitFor();
    await settled();
  } finally { releaseFirst(); }
  await (await late).finished();
  await page.evaluate(() => import('/admin/ui/output.js').then(module => module.refresh()));
  assert.equal(await title.textContent(), second.name);

  await go('output?tuner=absent-test-tuner');
  await page.getByText('This tuner is no longer available.', {exact: true}).waitFor();
  await settled();

  await page.route('**/api/profiles', route => route.fulfill({status: 503, body: 'Temporarily unavailable'}), {times: 1});
  await go('output');
  await status.filter({hasText: 'Unable to load tuners. Retrying shortly.'}).waitFor();
  await link(first).waitFor();
  await settled();

  await page.route('**/api/settings', route => route.fulfill({status: 503, body: 'Temporarily unavailable'}), {times: 1});
  await page.reload();
  await status.filter({hasText: 'Unable to load tuner settings. Retrying shortly.'}).waitFor();
  await link(second).waitFor();
  await settled();
  assert.deepEqual(uncaught, []);
  console.log('PASS tuner directory, empty and missing states, delayed navigation, settings and lineup retry');
} finally { await browser.close(); }
