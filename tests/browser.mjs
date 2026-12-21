import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';

const pluginPath = '/v0/resource/plugins/model-fingerprint-guard/index.html';
const pluginURL = process.argv[2] + pluginPath;
const fixtureKey = 'fixture-management-only';
const lightColors = { theme: 'light', page: 'rgb(239, 236, 229)', button: 'rgb(14, 63, 102)' };
const darkColors = { theme: 'dark', page: 'rgb(21, 20, 18)', button: 'rgb(29, 95, 143)' };
const legacyColors = { theme: 'light', page: 'rgb(250, 249, 245)', button: 'rgb(139, 134, 128)' };
const manualLogin = `(() => {
  document.getElementById('key').value = ${JSON.stringify(fixtureKey)};
  document.getElementById('login').requestSubmit();
})()`;

// Model the declarations in the two pinned themes.scss versions. Some colors
// differ from the built-ins so the assertions require a real cross-document read.
const panelThemeStyles = `
:root {
  --bg-secondary: #faf9f5;
  --bg-primary: #f0eee8;
  --text-primary: #2d2a26;
  --border-color: #e3e1db;
  --primary-color: #8b8680;
  --primary-hover: #7f7a74;
  --primary-contrast: white;
  --failure-badge-bg: rgba(198, 87, 70, .14);
  --failure-badge-text: #8a3a30;
  --action: magenta;
}
:root[data-theme='dark'] {
  --bg-secondary: #181a1e;
  --primary-color: #5fa8de;
  --primary-hover: #7bbbe8;
  --primary-solid: #226394;
  --primary-solid-hover: #2b75a9;
  --primary-contrast: #f1f7fc;
}
:root[data-theme='white'] {
  --bg-secondary: white;
  --primary-color: #244563;
  --primary-solid: var(--primary-color);
  --primary-hover: #15507f;
  --primary-solid-hover: 12px;
}
`;

function readColors(doc) {
  const button = doc?.getElementById('connect');
  if (!button) return;
  const root = doc.documentElement;
  const view = doc.defaultView;
  return {
    theme: root.dataset.theme,
    page: view.getComputedStyle(root).backgroundColor,
    button: view.getComputedStyle(button).backgroundColor,
  };
}

// Mirror the v1.29.1 panel's remembered Zustand record using fixture credentials.
function panelRecord(host, state) {
  const mask = Buffer.from('cli-proxy-api-webui::secure-storage|' + host);
  const bytes = Buffer.from(JSON.stringify({ state, version: 0 }));
  return 'enc::v2::' + bytes.map((byte, i) => byte ^ mask[i % mask.length]).toString('base64');
}
const profile = await mkdtemp(join(tmpdir(), 'mfg-browser-'));
const chrome = spawn(process.env.MFG_CHROMIUM || 'chromium', [
  '--headless', '--no-sandbox', '--no-first-run', '--disable-background-networking',
  '--remote-debugging-port=0', '--user-data-dir=' + profile, 'about:blank',
], { stdio: 'ignore' });
chrome.on('error', error => console.error(error.message));
const exit = new Promise(resolve => chrome.once('close', resolve));

async function until(check, timeoutMessage = 'Timed out waiting for the browser flow') {
  for (let attempt = 0; attempt < 75; attempt++) {
    const result = await check();
    if (result) return result;
    await sleep(150);
  }
  assert.fail(timeoutMessage);
}

try {
  const port = await until(async () => {
    try {
      return (await readFile(join(profile, 'DevToolsActivePort'), 'utf8')).split('\n')[0];
    } catch {
      return '';
    }
  });
  const tabs = await fetch('http://127.0.0.1:' + port + '/json/list').then(response => response.json());
  const socket = new WebSocket(tabs.find(tab => tab.type === 'page').webSocketDebuggerUrl);
  const listeners = new Map();
  let sequence = 0;
  socket.addEventListener('message', event => {
    const data = JSON.parse(event.data);
    if (data.id && listeners.has(data.id)) {
      const [resolve, reject] = listeners.get(data.id);
      listeners.delete(data.id);
      if (data.error) reject(new Error(data.error.message));
      else resolve(data.result);
    }
  });
  await new Promise((resolve, reject) => {
    socket.addEventListener('open', resolve, { once: true });
    socket.addEventListener('error', reject, { once: true });
  });
  function send(method, params) {
    return new Promise((resolve, reject) => {
      sequence++;
      listeners.set(sequence, [resolve, reject]);
      socket.send(JSON.stringify({ id: sequence, method, params }));
    });
  }
  async function evaluate(expression, contextId) {
    const result = await send('Runtime.evaluate', { expression, contextId, returnByValue: true, awaitPromise: true });
    if (result.exceptionDetails) {
      throw new Error(result.exceptionDetails.exception?.description || result.exceptionDetails.text);
    }
    return result.result.value;
  }
  async function hover(selector, frameSelector) {
    const point = await evaluate(`(async () => {
      const frame = ${frameSelector ? `document.querySelector(${JSON.stringify(frameSelector)})` : 'null'};
      frame?.scrollIntoView({ block: 'center', inline: 'center' });
      const target = (frame?.contentDocument || document).querySelector(${JSON.stringify(selector)});
      target.scrollIntoView({ block: 'center', inline: 'center' });
      await new Promise(resolve => requestAnimationFrame(resolve));
      const { x, y, width, height } = target.getBoundingClientRect();
      const offset = frame?.getBoundingClientRect();
      return { x: x + width / 2 + (offset ? offset.x + frame.clientLeft : 0),
        y: y + height / 2 + (offset ? offset.y + frame.clientTop : 0) };
    })()`);
    await send('Input.dispatchMouseEvent', { type: 'mouseMoved', ...point });
  }
  const colorsIn = doc => `(${readColors.toString()})(${doc})`;
  async function checkColors(expected, read = () => evaluate(colorsIn('document'))) {
    await until(async () => {
      const actual = await read();
      return actual?.theme === expected.theme && actual.page === expected.page && actual.button === expected.button;
    }, `Expected rendered colors ${JSON.stringify(expected)}`);
  }
  const frameColors = () => evaluate(colorsIn("document.querySelector('#theme-fixture').contentDocument"));
  async function checkFrameHover(expected) {
    await hover('#connect', '#theme-fixture');
    const mouseOverButton = `document.querySelector('#theme-fixture').contentDocument.getElementById('connect').matches(':hover')`;
    await until(() => evaluate(mouseOverButton));
    await until(async () => (await frameColors()).button === expected, `Expected hover color ${expected}`);
    await send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 0, y: 0 });
    await until(async () => !await evaluate(mouseOverButton));
  }
  async function checkDetectionTooltip(selector) {
    await hover(selector);
    await until(() => evaluate(`(() => {
      const tooltip = document.getElementById('detection-tooltip');
      const anchor = document.querySelector(${JSON.stringify(selector)});
      const { left, right, top, bottom } = tooltip.getBoundingClientRect();
      const style = getComputedStyle(anchor);
      return !tooltip.hidden && tooltip.textContent === anchor.getAttribute('aria-label')
        && /\\d{1,2}:\\d{2}:\\d{2}/.test(tooltip.textContent)
        && style.outlineStyle === 'solid' && style.outlineOffset === '1px'
        && left >= 0 && right <= innerWidth && top >= 0 && bottom <= innerHeight;
    })()`));
    await send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 0, y: 0 });
    await until(() => evaluate('document.getElementById("detection-tooltip").hidden'));
  }
  async function useSingleItemPages(kind) {
    await evaluate(`(() => {
      const size = document.getElementById('${kind}-page-size');
      size.add(new Option('1'));
      size.value = '1';
      size.dispatchEvent(new Event('change'));
    })()`);
    await until(() => evaluate(`!document.getElementById('${kind}-next').disabled`));
  }
  const emulateTheme = value => send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value }] });
  const resource = await fetch(pluginURL);
  assert.equal(resource.headers.get('Content-Security-Policy'),
    "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'");
  await resource.body.cancel();
  await emulateTheme('light');
  await send('Emulation.setDeviceMetricsOverride', { width: 1024, height: 768, deviceScaleFactor: 1, mobile: false });
  await send('Page.navigate', { url: pluginURL });
  await until(() => evaluate('document.readyState === "complete" && !!document.querySelector("#login")'));
  await checkColors(lightColors);
  await emulateTheme('dark');
  await checkColors(darkColors);
  await emulateTheme('light');
  await checkColors(lightColors);
  const centeredLogin = `(() => {
    const { x, y, width, height } = document.getElementById('login').getBoundingClientRect();
    return width > 0 && Math.abs(x + width / 2 - innerWidth / 2) < 8
      && Math.abs(y + height / 2 - innerHeight / 2) < 8;
  })()`;
  assert(await evaluate(centeredLogin));
  await send('Emulation.setDeviceMetricsOverride', { width: 375, height: 760, deviceScaleFactor: 1, mobile: true });
  assert(await evaluate(centeredLogin));
  await send('Emulation.clearDeviceMetricsOverride');
  await evaluate(manualLogin);
  await until(() => evaluate('!document.getElementById("workspace").hidden'));
  assert(await evaluate('!document.querySelector("#refresh, #logout")'));
  assert.equal(await evaluate('document.getElementById("key").value'), '');
  assert.equal(await evaluate('document.getElementById("runtime-native").textContent'), '开启');
  assert.equal(await evaluate('document.getElementById("runtime-auto-update").textContent'), '关闭');
  assert.equal(await evaluate('document.getElementById("runtime-refresh-interval").textContent'), '暂停（已配置 24h0m0s）');
  await send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-reduced-motion', value: 'no-preference' }] });
  assert.equal(await evaluate('getComputedStyle(document.querySelector("nav"), "::before").transitionDuration'), '0.2s');
  await evaluate(`(() => {
    const overview = document.querySelector('#tab-overview');
    overview.focus();
    overview.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
  })()`);
  assert(await evaluate('document.activeElement.id === "tab-auth" && !document.getElementById("auth").hidden'));
  assert.equal(await evaluate('document.querySelector("nav").dataset.activeTab'), 'auth');
  assert.equal(await evaluate('getComputedStyle(document.getElementById("auth")).animationName'), 'reveal');
  await send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-reduced-motion', value: 'reduce' }] });
  assert.equal(await evaluate('getComputedStyle(document.getElementById("auth")).animationName'), 'none');
  assert.equal(await evaluate('getComputedStyle(document.querySelector("nav"), "::before").transitionDuration'), '0s');
  await emulateTheme('light');
  await send('Emulation.setFocusEmulationEnabled', { enabled: true });
  await evaluate('document.querySelector("[data-tab=settings]").click()');
  assert(await evaluate('document.getElementById("save-settings").disabled'));
  assert(await evaluate('document.getElementById("settings-actions").hidden'));
  const samplingNames = ['api', 'reasoning_effort', 'service_tier'];
  const samplingValues = ['chat_completions', 'medium', 'flex'];
  const readSampling = (fields, member) => evaluate(`${JSON.stringify(samplingNames)}.map(name => {
    const select = document.querySelector('#${fields} [name=' + name + ']');
    return select.${member};
  })`);
  assert.deepEqual(await readSampling('default-fields', 'options[0].textContent'),
    ['按提供商自动选择', '模型默认（不传参）', '默认等级（不传参）']);
  assert.equal(await evaluate('document.querySelectorAll("#settings-fields [role=tabpanel]:not([hidden])").length'), 1);
  await evaluate(`(() => {
    const tab = document.getElementById('setting-tab-0');
    tab.focus();
    tab.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
  })()`);
  assert.equal(await evaluate('document.activeElement.id'), 'setting-tab-1');
  const recoveryField = '.field:has([name="gateway_recheck_seconds"])';
  const recoveryTip = `getComputedStyle(document.querySelector('${recoveryField} .field-tooltip')).visibility`;
  await hover(recoveryField + ' label');
  assert.equal(await evaluate(recoveryTip), 'hidden');
  await hover(recoveryField + ' .field-tip');
  await until(async () => await evaluate(recoveryTip) === 'visible');
  const configured = await evaluate(`(() => {
    const input = document.querySelector('input[name="history_limit"]');
    const interval = document.querySelector('input[name="mismatch_recheck_seconds"]');
    const recovery = document.querySelector('input[name="gateway_recheck_seconds"]');
    const parallel = document.querySelector('select[name="parallel_challenges"]');
    if (interval?.value !== '172800' || interval.closest('fieldset').querySelector('legend').textContent !== '扫描与复检') return 'confirmed mismatch interval: ' + interval?.value;
    if (recovery?.value !== '3600' || parallel?.value !== 'true') return 'recovery interval and parallel challenges: ' + recovery?.value + ', ' + parallel?.value;
    if (document.querySelector('[name="auto_disable"], [name="max_isolation_seconds"], [name="expiry"]')) return 'retired setting is visible';
    recovery.value = 7200;
    parallel.value = 'false';
    input.value = 42;
    interval.value = 43200;
    ${JSON.stringify(samplingNames)}.forEach((name, i) => {
      document.querySelector('#default-fields [name=' + name + ']').value = ${JSON.stringify(samplingValues)}[i];
    });
    interval.dispatchEvent(new Event('input', { bubbles: true }));
    return !document.getElementById('save-settings').disabled;
  })()`);
  assert.equal(configured, true);
  assert(await evaluate('!document.getElementById("settings-actions").hidden && getComputedStyle(document.getElementById("settings-actions")).position === "fixed"'));
  await send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-reduced-motion', value: 'no-preference' }] });
  await send('Emulation.setDeviceMetricsOverride', { width: 375, height: 600, deviceScaleFactor: 1, mobile: true });
  await evaluate('scrollTo(0, 0)');
  const measureDock = `(() => {
    const dock = document.getElementById('settings-actions');
    const { left, right, top, bottom } = dock.getBoundingClientRect();
    const form = document.getElementById('settings-form');
    if (form.style.getPropertyValue('--settings-actions-height') !== dock.offsetHeight + 'px') return null;
    return { top, bottom: innerHeight - bottom, inside: left >= 0 && right <= innerWidth };
  })()`;
  const beforeScroll = await until(async () => {
    const bounds = await evaluate(measureDock);
    return bounds && Math.abs(bounds.bottom - 12) < 1 && bounds.inside && bounds;
  }, 'Mobile settings padding did not catch up with the save bar height');
  assert(await evaluate(`(() => {
    const tabs = [...document.querySelectorAll('#settings-categories button')];
    return tabs.length === 6 && tabs[0].offsetTop === tabs[2].offsetTop && tabs[3].offsetTop > tabs[2].offsetTop
      && getComputedStyle(document.getElementById('setting-tab-1'), '::after').height === '2px';
  })()`));
  // The mobile viewport and the dock's ResizeObserver can change the scroll
  // range after the first scroll. Measure the final field at the actual end.
  await until(() => evaluate(`(async () => {
    window.scrollTo({ top: document.documentElement.scrollHeight, behavior: 'instant' });
    await new Promise(resolve => requestAnimationFrame(resolve));
    const field = document.querySelector('[name="jitter_seconds"]').getBoundingClientRect();
    const dock = document.getElementById('settings-actions').getBoundingClientRect();
    return scrollY > 100 && scrollY + innerHeight >= document.documentElement.scrollHeight - 1
      && field.bottom < dock.top;
  })()`), 'The last settings field must clear the save bar at the bottom of the page');
  assert.deepEqual(await evaluate(measureDock), beforeScroll, 'Save bar stays fixed while scrolling');
  await evaluate('document.getElementById("tab-overview").click()');
  assert(await evaluate('document.getElementById("settings-actions").hidden'));
  await evaluate('document.getElementById("tab-settings").click()');
  assert(await evaluate('!document.getElementById("settings-actions").hidden'));
  await send('Emulation.clearDeviceMetricsOverride');
  await emulateTheme('light');
  const modelMappings = await evaluate(`document.querySelector('textarea[name="expected_models"]').value`);
  await evaluate(`(() => {
    document.querySelector('textarea[name="expected_models"]').value = '{';
    document.getElementById('save-settings').click();
  })()`);
  await until(() => evaluate('!document.getElementById("settings-error").hidden && document.getElementById("settings-error").textContent.includes("JSON 格式有误")'));
  assert(await evaluate('!document.querySelector("[name=expected_models]").closest("[role=tabpanel]").hidden'));
  await evaluate(`(() => {
    const mappings = document.querySelector('textarea[name="expected_models"]');
    mappings.value = ${JSON.stringify(modelMappings)};
    mappings.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  assert(await evaluate('document.getElementById("settings-error").hidden'));
  await until(() => evaluate('performance.getEntriesByType("resource").filter(entry => entry.name.endsWith("/model-fingerprint-guard/state")).length > 1'));
  assert.equal(await evaluate('document.getElementById("settings-state").textContent'), '有未保存的更改');
  await evaluate('document.getElementById("reload-settings").click()');
  assert(await evaluate('document.getElementById("confirm-dialog").open && document.getElementById("confirm-title").textContent === "重新载入"'));
  await evaluate('document.getElementById("confirm-cancel").click()');
  assert.equal(await evaluate(`document.querySelector('input[name="mismatch_recheck_seconds"]').value`), '43200');
  await evaluate('document.getElementById("save-settings").click()');
  await until(() => evaluate('document.getElementById("notice-text").textContent === "全局设置已应用"'));
  assert.equal(await evaluate('getComputedStyle(document.getElementById("notice")).position'), 'fixed');
  await evaluate('document.getElementById("dismiss-notice").click()');
  assert(await evaluate('document.getElementById("notice").hidden'));
  assert.equal(await evaluate(`document.querySelector('input[name="mismatch_recheck_seconds"]').value`), '43200');
  assert.equal(await evaluate(`document.querySelector('input[name="gateway_recheck_seconds"]').value`), '7200');
  assert.equal(await evaluate(`document.querySelector('select[name="parallel_challenges"]').value`), 'false');
  assert.deepEqual(await readSampling('default-fields', 'value'), samplingValues);
  assert.deepEqual(await evaluate(`${JSON.stringify(samplingNames)}.map(name => view.auths[1].policy[name])`), samplingValues);
  assert(await evaluate('document.getElementById("save-settings").disabled'));
  assert(await evaluate('document.getElementById("settings-actions").hidden'));
  await evaluate(`(() => {
    const input = document.querySelector('[name="expected_models"]');
    const value = input.value;
    input.value += ' ';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    if (document.getElementById('settings-actions').hidden) throw new Error('save bar stayed hidden');
    input.value = value;
    input.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  assert(await evaluate('document.getElementById("settings-actions").hidden'));
  await evaluate('document.querySelector("[data-tab=auth]").click()');
  assert.equal(await evaluate('document.querySelectorAll("#auth-cards article").length'), 2);
  await until(() => evaluate('document.querySelector("#auth-provider option[value=kimi]") !== null && cooldownDeadlines instanceof Map'));
  assert.equal(await evaluate('getComputedStyle(document.querySelector("#auth-cards .detection-square.failed")).backgroundColor'), 'rgb(224, 170, 20)');
  assert(await evaluate('document.querySelector("#auth-cards article").textContent.includes("预期 / 识别模型")'));
  assert.equal(await evaluate('document.querySelector("#auth-cards article .badge.pending")?.textContent'), '待恢复复检');
  const failedSquares = await evaluate('document.querySelectorAll("#auth-cards .detection-squares .failed").length');
  assert(failedSquares > 0);
  assert.match(await evaluate('document.querySelector("#auth-cards .detection-summary")?.textContent'),
    new RegExp('一致 0 / 不一致 0 / 失败 ' + failedSquares + ' · 一致率 0%'));
  await checkDetectionTooltip('#auth-cards .detection-square');
  await evaluate(`(() => {
    const search = document.getElementById('auth-search');
    search.value = 'no-matching-credential';
    search.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await until(() => evaluate('!document.getElementById("auth-empty").hidden'));
  await evaluate('document.querySelector("#auth-empty button").click()');
  await until(() => evaluate('document.querySelectorAll("#auth-cards article").length === 2'));
  await evaluate(`(() => {
    const provider = document.getElementById('auth-provider');
    provider.add(new Option('missing', 'missing'));
    provider.value = 'missing';
    provider.dispatchEvent(new Event('change'));
  })()`);
  await until(() => evaluate('!document.getElementById("auth-empty").hidden'));
  await evaluate('document.querySelector("#auth-empty button").click()');
  await until(() => evaluate('document.querySelectorAll("#auth-cards article").length === 2 && !document.getElementById("auth-provider").value'));
  await useSingleItemPages('auth');
  const firstAuth = await evaluate('document.querySelector("#auth-cards article").dataset.auth');
  assert.equal(await evaluate('document.querySelectorAll("#auth-cards article").length'), 1);
  await evaluate('document.querySelector("#auth-cards input[type=checkbox]").click()');
  assert.equal(await evaluate('getComputedStyle(document.getElementById("batch-actions")).position'), 'fixed');
  await evaluate('document.getElementById("auth-next").click()');
  await until(() => evaluate('document.getElementById("auth-page-number").textContent === "第 2 / 2 页"'));
  assert.notEqual(await evaluate('document.querySelector("#auth-cards article").dataset.auth'), firstAuth);
  assert.equal(await evaluate('document.getElementById("selected-count").textContent'), '已选 1 项');
  await evaluate('document.getElementById("batch-filtered").click()');
  assert.equal(await evaluate('document.getElementById("selected-count").textContent'), '已选 2 项');
  await evaluate('document.getElementById("batch-invert").click()');
  assert.equal(await evaluate('document.getElementById("selected-count").textContent'), '已选 1 项');
  await evaluate(`(() => {
    document.getElementById('clear-selection').click();
    const size = document.getElementById('auth-page-size');
    size.value = '20';
    size.dispatchEvent(new Event('change'));
  })()`);
  await until(() => evaluate('document.querySelectorAll("#auth-cards article").length === 2'));
  await evaluate('document.querySelector("#auth-cards input[type=checkbox]").click()');
  assert(await evaluate('!document.getElementById("batch-actions").hidden && document.getElementById("selected-count").textContent === "已选 1 项"'));
  await evaluate('document.getElementById("batch-check").click()');
  assert(await evaluate('document.getElementById("confirm-dialog").open && document.getElementById("confirm-title").textContent === "发起检测"'));
  await evaluate('document.getElementById("confirm-cancel").click()');
  await evaluate('document.getElementById("batch-on").click()');
  assert(await evaluate('document.getElementById("confirm-dialog").open && document.getElementById("confirm-title").textContent === "启用检测"'));
  await evaluate('document.getElementById("confirm-submit").click()');
  await until(() => evaluate('document.getElementById("notice-text").textContent === "批量设置已保存"'));
  await evaluate('document.querySelector(\'[data-layout="table"]\').click()');
  assert.equal(await evaluate('document.querySelectorAll("#auth-rows tr").length'), 2);
  assert(await evaluate('document.querySelector("#auth thead").textContent.includes("认证 / 提供商")'));
  assert(await evaluate('document.querySelector("#auth thead").textContent.includes("预期 / 识别模型")'));
  assert.equal(await evaluate('document.querySelector("#auth thead th:nth-child(7)").textContent'), '结果');
  const badgesAligned = await evaluate(`(() => {
    const status = document.querySelector('#auth-rows .auth-status');
    const [state, queue] = status.querySelectorAll('.badge');
    const enabled = status.querySelector('small');
    return state.getBoundingClientRect().top === queue.getBoundingClientRect().top
      && state.getBoundingClientRect().left === enabled.getBoundingClientRect().left;
  })()`);
  assert(badgesAligned);
  assert(await evaluate('document.querySelector("#auth-rows input[type=checkbox]").checked'));
  await evaluate('document.getElementById("clear-selection").click()');
  assert(await evaluate('document.getElementById("batch-actions").hidden'));
  await evaluate('document.querySelector("#auth-rows [data-control=details]").click()');
  assert(await evaluate('document.getElementById("details-dialog").open'));
  const detailLabels = await evaluate('Array.from(document.querySelectorAll("#auth-detail-rows dt"), node => node.textContent)');
  assert.deepEqual(detailLabels, ['触发原因', '触发时间', '下次检测']);
  assert.equal(await evaluate('document.querySelector("#auth-detail-rows dd").textContent'), 'HTTP 状态');
  assert(await evaluate('!document.getElementById("auth-rows").textContent.includes("下次检测")'));
  await evaluate('document.getElementById("close-details").click()');
  await send('Emulation.setDeviceMetricsOverride', { width: 375, height: 760, deviceScaleFactor: 1, mobile: true });
  assert(await evaluate(`(() => {
    const table = document.querySelector('#auth .table-wrap');
    return document.documentElement.scrollWidth === 375 && table.scrollWidth > table.clientWidth;
  })()`));
  await evaluate('document.querySelector("#auth-rows .selection-check").click()');
  assert.equal(await evaluate(`(() => {
    const rect = document.getElementById('batch-actions').getBoundingClientRect();
    return rect.width > 0 && rect.left >= 0 && rect.right <= innerWidth && rect.bottom <= innerHeight;
  })()`), true);
  await evaluate('document.getElementById("clear-selection").click()');
  await checkDetectionTooltip('#auth-rows .detection-square');
  await evaluate('document.querySelector("#auth-rows [data-control=settings]").click()');
  assert.equal(await evaluate('document.activeElement.name'), 'enabled');
  assert.deepEqual(await readSampling('auth-fields', 'options[0].textContent'), ['继承', '继承', '继承']);
  const authTip = 'getComputedStyle(document.querySelector("#auth-fields .field-tooltip")).visibility';
  assert.equal(await evaluate(authTip), 'hidden');
  await hover('#auth-fields .field-tip');
  await until(async () => await evaluate(authTip) === 'visible');
  await evaluate(`(() => {
    const row = document.querySelector('#auth-fields select[name="idle"]');
    row.value = 'false';
    document.querySelector('#auth-fields select[name="api"]').value = 'messages';
    document.querySelector('#auth-fields select[name="reasoning_effort"]').value = 'low';
    document.querySelector('#auth-fields select[name="service_tier"]').value = 'fast';
    document.getElementById('auth-form').requestSubmit();
  })()`);
  await until(() => evaluate('document.getElementById("notice-text").textContent === "认证设置已保存"'));
  await evaluate('document.querySelector("#auth-rows [data-control=settings]").click()');
  assert.deepEqual(await evaluate('["api", "reasoning_effort", "service_tier"].map(name => document.querySelector("#auth-fields select[name=" + name + "]").value)'), ['messages', 'low', 'fast']);
  await evaluate('document.getElementById("close-dialog").click()');
  assert.equal(await evaluate('document.querySelector("#auth-rows [data-control=cancel]").title'),
    '取消自动复检，保持隔离并等待人工处理');
  await evaluate('document.querySelector("#auth-rows [data-control=cancel]").click()');
  await until(() => evaluate('document.getElementById("notice-text").textContent === "已取消检测"'));
  assert(await evaluate('!document.querySelector("#auth-rows [data-control=cancel], #auth-rows .badge.pending")'));
  assert(await evaluate('document.querySelector("#auth-rows .badge.isolated") !== null'));
  assert.match(await evaluate('document.querySelector("#auth-rows .auth-status").textContent'), /待人工处理/);
  assert(await evaluate('document.querySelector("#auth-rows [data-control=check]:not(:disabled)") !== null'));
  assert(await evaluate('document.querySelector("#auth-rows [data-control=release]:not(:disabled)") !== null'));
  await evaluate('document.querySelector("#auth-rows [data-control=details]").click()');
  assert.deepEqual(await evaluate('Array.from(document.querySelectorAll("#auth-detail-rows dt"), node => node.textContent)'),
    ['触发原因', '触发时间']);
  await evaluate('document.getElementById("close-details").click()');
  await evaluate('document.querySelector("[data-tab=history]").click()');
  assert.deepEqual(await evaluate('["match", "transient"].map(status => document.getElementById("history-filter").querySelector("option[value=" + status + "]").textContent)'), ['一致', '失败']);
  assert.deepEqual(await evaluate('Array.from(document.querySelectorAll("#history thead th")).map(cell => cell.textContent)'),
    ['检测时间', '认证文件', '触发原因', '结果', '耗时', '处理结果', '详情']);
  assert(await evaluate('document.getElementById("history-rows").textContent.includes("证据不足")'));
  await evaluate('document.getElementById("history-filter").value = "inconclusive"; document.getElementById("history-filter").onchange()');
  await until(() => evaluate('[...document.querySelectorAll("#history-rows tr")].every(row => row.cells[3].textContent === "证据不足")'));
  await evaluate('document.querySelector("#history-rows [data-control=history-detail]").click()');
  assert.match(await evaluate('document.querySelector("#history-detail-models dd:last-child").textContent'), /%$/);
  await until(async () => {
    const error = await evaluate("document.getElementById('history-palette-error').hidden");
    assert(error, 'Fingerprint palette could not load');
    return evaluate('!document.getElementById("history-palette").hidden');
  });
  assert(await evaluate(`(() => {
    const models = document.getElementById('history-detail-models');
    const samples = [...document.querySelectorAll('#history-samples details')];
    const canvas = document.querySelector('#history-palette canvas');
    const pixels = canvas.getContext('2d').getImageData(0, 0, 12, 12).data;
    const colors = new Set(Array.from({ length: 144 }, (_, i) => String(pixels.slice(i*4, i*4+4))));
    return models.textContent.includes('识别模型（候选）') && models.querySelectorAll('dd')[2].textContent !== '—'
      && /%$/.test(models.querySelectorAll('dd')[3].textContent)
      && samples.length === 3 && samples.every(sample => !sample.open && sample.querySelector('pre').textContent.length > 80)
      && canvas.width === 12 && canvas.height === 12 && colors.size > 3;
  })()`));
  await evaluate('document.querySelector("#history-samples summary").click()');
  assert(await evaluate('document.querySelector("#history-samples details").open'));
  await evaluate('document.getElementById("close-history-detail").click()');
  await useSingleItemPages('history');
  assert.equal(await evaluate('document.querySelectorAll("#history-rows tr").length'), 1);
  await evaluate('document.getElementById("history-next").click()');
  await until(() => evaluate('document.getElementById("history-page-number").textContent.startsWith("第 2 /")'));
  assert.equal(await evaluate('document.querySelectorAll("#history-rows tr").length'), 1);
  assert(await evaluate('localStorage.length === 0 && sessionStorage.length === 0'));
  const basePage = new URL('/healthz', pluginURL).href;
  const pages = ['overview', 'auth', 'settings', 'history'];
  const isPage = page => evaluate(`document.readyState === 'complete' && location.hash === '#/${page}'
    && document.querySelector('#tab-${page}')?.getAttribute('aria-selected') === 'true'
    && !document.getElementById('${page}').hidden
    && document.querySelectorAll('#workspace > [role=tabpanel]:not([hidden])').length === 1`);
  for (const page of pages) {
    await send('Page.navigate', { url: basePage });
    await until(() => evaluate('location.pathname === "/healthz" && document.readyState === "complete"'));
    await send('Page.navigate', { url: `${pluginURL}#/${page}` });
    await until(() => isPage(page));
    await evaluate(manualLogin);
    await until(() => evaluate('!document.getElementById("workspace").hidden'));
    assert(await isPage(page));
    await evaluate('window.routeReloadMarker = true');
    await send('Page.reload', {});
    await until(() => evaluate('document.readyState === "complete" && !window.routeReloadMarker'));
    assert(await isPage(page), `Reloaded ${page}`);
  }
  await evaluate(manualLogin);
  await until(() => evaluate('!document.getElementById("workspace").hidden'));
  for (const page of pages) {
    await evaluate(`document.getElementById('tab-${page}').click()`);
    assert(await isPage(page));
  }
  const navigation = await send('Page.getNavigationHistory', {});
  for (const [step, page] of [[-1, 'settings'], [-2, 'auth'], [-1, 'settings'], [0, 'history']]) {
    await send('Page.navigateToHistoryEntry', { entryId: navigation.entries[navigation.currentIndex + step].id });
    await until(() => isPage(page));
  }
  assert(await evaluate('!document.getElementById("copy-page-link")'));
  await evaluate('location.hash = "#/unknown"');
  await until(() => isPage('overview'));
  console.log('Chromium: all four hash routes opened directly and supported reload and back/forward');
  // Use a same-origin host page for the parent. The plugin's policy blocks nested frames.
  await send('Page.navigate', { url: basePage });
  await until(() => evaluate('location.pathname === "/healthz" && document.readyState === "complete"'));
  await emulateTheme('light');
  await evaluate(`(() => {
    const styles = document.createElement('style');
    styles.textContent = ${JSON.stringify(panelThemeStyles)};
    document.head.append(styles);
    const frame = document.createElement('iframe');
    frame.id = 'theme-fixture';
    frame.src = ${JSON.stringify(pluginURL)};
    frame.width = '640';
    frame.height = '460';
    document.body.append(frame);
  })()`);
  await checkColors(legacyColors, frameColors);
  await checkFrameHover('rgb(127, 122, 116)');
  assert.deepEqual(await evaluate(`(() => {
    const doc = document.querySelector('#theme-fixture').contentDocument;
    const view = doc.defaultView;
    const card = view.getComputedStyle(doc.querySelector('.login-heading .brand-icon'));
    const status = doc.getElementById('login-status');
    status.classList.add('error');
    const error = view.getComputedStyle(status);
    return [card.backgroundColor, card.borderTopColor, view.getComputedStyle(doc.documentElement).color,
      error.backgroundColor, error.color];
  })()`), ['rgb(240, 238, 232)', 'rgb(227, 225, 219)', 'rgb(45, 42, 38)', 'rgba(198, 87, 70, 0.14)', 'rgb(138, 58, 48)']);
  await evaluate('document.documentElement.dataset.theme = "white"');
  const whiteColors = { theme: 'white', page: 'rgb(255, 255, 255)', button: 'rgb(36, 69, 99)' };
  await checkColors(whiteColors, frameColors);
  await checkFrameHover('rgb(21, 80, 127)');
  await evaluate('document.documentElement.dataset.theme = "dark"');
  await checkColors({ theme: 'dark', page: 'rgb(24, 26, 30)', button: 'rgb(34, 99, 148)' }, frameColors);
  await checkFrameHover('rgb(43, 117, 169)');
  await evaluate(`(() => {
    const root = document.documentElement;
    for (const [name, value] of Object.entries({
      '--bg-secondary': 'url(/not-a-color)', '--primary-solid': 'currentColor',
      '--primary-color': '12px', '--primary-solid-hover': 'var(--unknown)', '--primary-hover': 'inherit',
    })) root.style.setProperty(name, value);
    root.removeAttribute('data-theme');
  })()`);
  await checkColors(lightColors, frameColors);
  await checkFrameHover('rgb(21, 80, 127)');

  // A reopened frame reads the new palette even if the selected theme is unchanged.
  await evaluate(`(() => {
    const root = document.documentElement;
    root.style.setProperty('--bg-secondary', '#e8e4d8');
    root.style.setProperty('--primary-solid', '#0e3f66');
    const frame = document.getElementById('theme-fixture');
    frame.replaceWith(frame.cloneNode());
  })()`);
  await checkColors({ ...lightColors, page: 'rgb(232, 228, 216)' }, frameColors);
  console.log('Chromium: same-origin live palette, legacy colors, button hover, invalid values and reopen passed');
  const { host, origin } = new URL(pluginURL);
  const remembered = { apiBase: origin, managementKey: fixtureKey, rememberPassword: true };
  async function openPluginWithRecord(raw, loggedIn = true) {
    await evaluate(`(() => {
      localStorage.setItem('cli-proxy-auth', ${JSON.stringify(raw)});
      localStorage.setItem('isLoggedIn', ${JSON.stringify(String(loggedIn))});
      const oldFrame = document.querySelector('#theme-fixture');
      const frame = oldFrame.cloneNode();
      oldFrame.replaceWith(frame);
    })()`);
    await until(() => evaluate(`(() => {
      const doc = document.querySelector('#theme-fixture').contentDocument;
      return doc.readyState === 'complete' && !!doc.getElementById('login');
    })()`));
  }
  function pluginFrame(expression) {
    return evaluate(`(() => {
      const doc = document.getElementById('theme-fixture')?.contentDocument;
      return !!doc?.getElementById('login') && (${expression});
    })()`);
  }
  const manualForm = "!doc.getElementById('login-page').hidden && !doc.getElementById('login-fields').hidden && !doc.getElementById('connect').disabled";
  const workspaceOpen = "!doc.getElementById('workspace').hidden && doc.getElementById('login-page').hidden";
  for (const [record, loggedIn] of [
    ['enc::v2::invalid!', true],
    [panelRecord(host, { ...remembered, apiBase: origin + '/other-instance' }), true],
    [panelRecord(host, { ...remembered, apiBase: 'https://other.example' }), true],
    [panelRecord(host, { ...remembered, rememberPassword: false }), true],
    [panelRecord(host, remembered), false],
  ]) {
    await openPluginWithRecord(record, loggedIn);
    assert(await pluginFrame(manualForm + " && doc.getElementById('login-status').hidden"));
  }
  const validRecord = panelRecord(host, remembered);
  await openPluginWithRecord(validRecord);
  await until(() => pluginFrame(workspaceOpen));
  await pluginFrame("doc.getElementById('tab-settings').click()");
  assert(await pluginFrame("doc.defaultView.location.hash === '#/settings' && !doc.getElementById('settings').hidden"));
  assert.equal(await evaluate('location.href'), basePage);
  await pluginFrame("(doc.defaultView.routeReloadMarker = true, doc.defaultView.location.reload())");
  await until(() => pluginFrame(workspaceOpen + " && !doc.defaultView.routeReloadMarker && doc.defaultView.location.hash === '#/settings' && !doc.getElementById('settings').hidden"));
  assert(await pluginFrame("doc.getElementById('key').value === ''"));
  await evaluate(`(() => {
    const frame = document.getElementById('theme-fixture');
    frame.width = '375';
    frame.height = '480';
    frame.hidden = false;
  })()`);
  await pluginFrame(`(() => {
    const input = doc.querySelector('[name="history_limit"]');
    input.value = Number(input.value) + 1;
    input.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  const dockInFrame = `(() => {
    const dock = doc.getElementById('settings-actions');
    return !dock.hidden && Math.abs(doc.defaultView.innerHeight - dock.getBoundingClientRect().bottom - 12) < 1;
  })()`;
  await until(() => pluginFrame(dockInFrame));
  await pluginFrame('doc.defaultView.scrollTo(0, doc.documentElement.scrollHeight)');
  await until(() => pluginFrame('doc.defaultView.scrollY > 100 && ' + dockInFrame));
  await openPluginWithRecord(validRecord);
  await until(() => pluginFrame(workspaceOpen));
  assert(await evaluate(`localStorage.length === 2 && localStorage.getItem('isLoggedIn') === 'true'
    && localStorage.getItem('cli-proxy-auth') === ${JSON.stringify(validRecord)} && sessionStorage.length === 0`));
  await openPluginWithRecord(panelRecord(host, { ...remembered, managementKey: 'fixture-expired' }));
  await until(() => pluginFrame(manualForm + " && doc.getElementById('login-status').textContent.includes('自动登录未成功')"));
  assert(await pluginFrame("doc.getElementById('key').value === ''"));
  await pluginFrame(`(() => {
    doc.getElementById('key').value = ${JSON.stringify(fixtureKey)};
    doc.getElementById('login').requestSubmit();
  })()`);
  await until(() => pluginFrame(workspaceOpen));

  if (process.argv[3]) {
    const accessOrigin = new URL(process.argv[3]);
    const protectedURL = new URL(pluginPath, accessOrigin).href;
    const parentURL = new URL('/healthz', accessOrigin).href;
    await send('Page.navigate', { url: parentURL });
    await until(() => evaluate(`location.href === ${JSON.stringify(parentURL)} && document.readyState === 'complete'`));
    await emulateTheme('light');
    await evaluate(`(() => {
      const root = document.documentElement;
      root.dataset.theme = 'white';
      root.style.setProperty('--bg-secondary', 'magenta');
      root.style.setProperty('--primary-solid', 'magenta');
      const frame = document.createElement('iframe');
      frame.src = ${JSON.stringify(pluginURL)};
      document.body.append(frame);
    })()`);
    const frameId = await until(async () => {
      const { frameTree } = await send('Page.getFrameTree', {});
      return frameTree.childFrames?.find(child => child.frame.url.startsWith(pluginURL))?.frame.id;
    });
    assert(await evaluate('document.querySelector("iframe").contentDocument === null'));
    const { executionContextId } = await send('Page.createIsolatedWorld', { frameId });
    const crossOriginColors = () => evaluate(colorsIn('document'), executionContextId);
    await checkColors(lightColors, crossOriginColors);
    await emulateTheme('dark');
    await checkColors(darkColors, crossOriginColors);
    await emulateTheme('light');
    await checkColors(lightColors, crossOriginColors);
    assert(await evaluate('!document.getElementById("login-fields").hidden && document.getElementById("workspace").hidden', executionContextId));
    console.log('Chromium: cross-origin frame used browser light/dark preference and required manual login');

    await send('Page.navigate', { url: protectedURL });
    await until(() => evaluate(`location.href === ${JSON.stringify(protectedURL + '#/overview')} && document.readyState === 'complete'`));
    await evaluate(manualLogin);
    await until(() => evaluate('!document.getElementById("login-status").hidden'));
    assert(await evaluate('document.getElementById("workspace").hidden'));

    const cookie = await send('Network.setCookie', {
      url: protectedURL, name: 'CF_Authorization', value: 'fixture-access-session',
      path: '/', httpOnly: true, sameSite: 'Lax',
    });
    assert(cookie.success);
    assert(await evaluate('!document.cookie.includes("CF_Authorization")'));
    await evaluate(manualLogin);
    await until(() => evaluate('!document.getElementById("workspace").hidden || document.querySelector("#login-status.error") !== null'));
    assert(await evaluate('!document.getElementById("workspace").hidden'), 'Manual login with an Access session cookie');

    const record = panelRecord(accessOrigin.host, { ...remembered, apiBase: accessOrigin.origin });
    await evaluate(`(() => {
      localStorage.setItem('cli-proxy-auth', ${JSON.stringify(record)});
      localStorage.setItem('isLoggedIn', 'true');
    })()`);
    await send('Page.navigate', { url: parentURL });
    await until(() => evaluate(`location.href === ${JSON.stringify(parentURL)} && document.readyState === 'complete'`));
    await evaluate(`(() => {
      const frame = document.createElement('iframe');
      frame.id = 'theme-fixture';
      frame.src = ${JSON.stringify(protectedURL)};
      frame.hidden = true;
      document.body.append(frame);
    })()`);
    await until(() => pluginFrame("doc?.getElementById('workspace') && (" + workspaceOpen + ")"));
    console.log('Chromium: manual and automatic login through a cookie-protected management endpoint passed');
  }
  socket.close();
  console.log('Chromium: login, session reload, themes, credential queue and history, settings tooltips and toast passed');
} finally {
  chrome.kill();
  await exit;
  await rm(profile, { recursive: true, force: true, maxRetries: 6, retryDelay: 100 });
}
