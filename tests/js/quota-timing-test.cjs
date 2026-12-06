const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');

const app = fs.readFileSync(path.join(__dirname, '../../internal/web/static/app.js'), 'utf8');
const forkUI = fs.readFileSync(path.join(__dirname, '../../internal/web/static/fork-ui.js'), 'utf8');

function extract(name, src = app) {
  const start = src.indexOf('function ' + name + '(');
  assert.notEqual(start, -1, `missing function ${name}`);
  const end = src.indexOf('\n}', start) + 2;
  return src.slice(start, end);
}

function makeTimingContext(extra = {}) {
  const ctx = vm.createContext({
    State: {
      currentQuotas: {},
      providerSettings: {},
      antigravityAccount: 1,
      antigravityAccounts: [],
      currentRequestSeq: 1,
    },
    statusConfig: {
      healthy: { label: 'Healthy', icon: 'M0 0' },
      warning: { label: 'Warning', icon: 'M0 0' },
      danger: { label: 'Danger', icon: 'M0 0' },
      critical: { label: 'Critical', icon: 'M0 0' },
    },
    anthropicQuotaIcons: {},
    anthropicDisplayNames: {
      five_hour: '5-Hour Limit',
      seven_day: 'Weekly All-Model',
      seven_day_sonnet: 'Weekly Sonnet',
      extra_usage: 'Extra Usage',
    },
    escapeHTML: s => String(s ?? '').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'),
    formatDuration: secs => {
      const s = Math.max(0, Math.floor(secs));
      const h = Math.floor(s / 3600);
      const m = Math.floor((s % 3600) / 60);
      return h > 0 ? `${h}h ${m}m` : `${m}m`;
    },
    getEffectiveTimezone: () => 'America/Chicago',
    getAntigravityIcon: () => '<circle cx="12" cy="12" r="10"/>',
    quotaModeLabel: (showingRemaining, usedPct) => showingRemaining ? `Remaining · ${usedPct.toFixed(1)}% used` : `Used · ${(100 - usedPct).toFixed(1)}% left`,
    quotaUsedPercent: q => typeof q.usagePercent === 'number' ? q.usagePercent : 0,
    animateValue: (el, _a, b, _d, fmt) => { el.textContent = fmt(b); },
    document: { getElementById: () => null, querySelectorAll: () => [] },
    ...extra,
  });
  for (const name of [
    'parseDateValue',
    'formatDateTime',
    'formatTimezoneOffsetLabel',
    'zonedDateKey',
    'formatResetTime',
    'setResetTimeElement',
    'freshnessLabel',
    'quotaResetDisplay',
  ]) {
    vm.runInContext(extract(name), ctx);
  }
  vm.runInContext(extract('overviewResetText', forkUI), ctx);
  vm.runInContext(extract('overviewResetHTML', forkUI), ctx);
  return ctx;
}

test('formatResetTime with fullDate includes full local date, time, and timezone even for today', () => {
  const ctx = makeTimingContext();
  const todayIso = new Date().toISOString();
  const formatted = ctx.formatResetTime(todayIso, { fullDate: true });
  assert.match(formatted, /^Reset at [A-Z][a-z]{2} \d{1,2}, \d{4}, \d{2}:\d{2} (UTC|GMT|[A-Z])/);
});

test('Anthropic cards show full local reset, Auto-start badge on 5h only, idle, awaiting reading, unavailable, and weekly auto-reset', () => {
  const cardsContainer = {
    innerHTML: '',
    dataset: {},
    querySelectorAll: () => [],
  };
  const ctx = makeTimingContext({
    State: {
      currentQuotas: {},
      providerSettings: { anthropic: { auto_start_5h: 'on' } },
    },
    document: {
      getElementById: id => id === 'quota-grid-anthropic' ? cardsContainer : null,
      querySelectorAll: () => [],
    },
  });
  for (const name of ['anthropicQuotaLabel', 'anthropicAutoStartBadge', 'renderAnthropicQuotaCards']) {
    vm.runInContext(extract(name), ctx);
  }

  const future5h = new Date(Date.now() + 2 * 3600 * 1000).toISOString();
  const future7d = new Date(Date.now() + 48 * 3600 * 1000).toISOString();
  ctx.renderAnthropicQuotaCards([
    { name: 'five_hour', displayName: '5-Hour Limit', utilization: 10, resetsAt: future5h, timeUntilResetSeconds: 7200, resetState: 'active', source: 'api', ageSeconds: 15 },
    { name: 'seven_day', displayName: 'Weekly All-Model', utilization: 30, resetsAt: future7d, timeUntilResetSeconds: 172800, resetState: 'active', autoResets: true, source: 'api', ageSeconds: 15 },
    { name: 'seven_day_sonnet', displayName: 'Weekly Sonnet', utilization: 5, resetsAt: null, resetState: 'unavailable', source: 'api', ageSeconds: 15 },
  ], 'quota-grid-anthropic');

  assert.match(cardsContainer.innerHTML, /5-Hour Limit[\s\S]*Auto-start/);
  assert.doesNotMatch(cardsContainer.innerHTML, /Weekly All-Model[\s\S]*Auto-start[\s\S]*progress-stats/);
  assert.match(cardsContainer.innerHTML, /Resets automatically/);
  assert.match(cardsContainer.innerHTML, /Reset time unavailable/);
  assert.match(cardsContainer.innerHTML, /20\d{2}/);

  ctx.renderAnthropicQuotaCards([
    { name: 'five_hour', displayName: '5-Hour Limit', utilization: 0, resetsAt: null, resetState: 'idle', source: 'api', ageSeconds: 10 },
    { name: 'seven_day', displayName: 'Weekly All-Model', utilization: 20, resetsAt: new Date(Date.now() - 60000).toISOString(), timeUntilResetSeconds: 0, resetElapsed: true, resetState: 'awaiting_reading', source: 'api', ageSeconds: 10 },
  ], 'quota-grid-anthropic');

  assert.match(cardsContainer.innerHTML, /Starts on first use/);
  assert.match(cardsContainer.innerHTML, /Waiting for a fresh reading/);
});

test('Anthropic starter panel distinguishes Next eligible from Resets and shows result, confirmation, and waiting reason', () => {
  const ctx = makeTimingContext();
  vm.runInContext(extract('quotaReadinessHTML'), ctx);
  const nextAt = new Date(Date.now() + 3600 * 1000).toISOString();
  const attemptedAt = new Date(Date.now() - 1800 * 1000).toISOString();
  const confirmedAt = new Date(Date.now() - 1700 * 1000).toISOString();
  const html = ctx.quotaReadinessHTML({
    starterStatuses: [{
      quota: 'five_hour',
      result: 'sent',
      attemptedAt,
      confirmedAt,
      waiting: 'Outside starter hours',
      nextAt,
    }],
  });
  assert.match(html, /Five-hour starter/);
  assert.match(html, /Request sent/);
  assert.match(html, /Window confirmed/);
  assert.match(html, /Outside starter hours/);
  assert.match(html, /Next eligible/);
});

test('Antigravity cards and All accounts view show isolated reset timing for default CLI and bridge accounts', () => {
  const cardsContainer = {
    innerHTML: '',
    dataset: {},
    querySelectorAll: () => [],
  };
  const ctx = makeTimingContext({
    State: {
      currentQuotas: {},
      providerSettings: {},
      antigravityAccount: 2,
      antigravityAccounts: [
        { id: 1, name: 'default' },
        { id: 2, name: 'Bridge Account' },
      ],
    },
    document: {
      getElementById: id => id === 'quota-grid-antigravity' ? cardsContainer : null,
      querySelectorAll: () => [],
    },
  });
  for (const name of ['renderAntigravityQuotaCards', 'overviewQuotaRow', 'accountOverviewQuotas', 'accountOverviewCardHTML']) {
    vm.runInContext(extract(name), ctx);
  }
  vm.runInContext(extract('accountConnectionHTML', forkUI), ctx);

  const future = new Date(Date.now() + 3600 * 1000).toISOString();
  const past = new Date(Date.now() - 120 * 1000).toISOString();
  ctx.renderAntigravityQuotaCards([
    { modelId: 'gemini-5h', displayName: 'Gemini 5h', usagePercent: 20, remainingPercent: 80, status: 'healthy', resetTime: future, timeUntilResetSeconds: 3600 },
    { modelId: '3p-5h', displayName: 'Claude + GPT 5h', usagePercent: 10, remainingPercent: 90, status: 'healthy', resetTime: past, timeUntilResetSeconds: 0, resetElapsed: true },
    { modelId: '3p-weekly', displayName: 'Claude + GPT Weekly', usagePercent: 0, remainingPercent: 100, status: 'healthy', resetTime: null },
  ], 'quota-grid-antigravity', 2);

  assert.equal(cardsContainer.dataset.accountId, '2');
  assert.match(cardsContainer.innerHTML, /1h 0m/);
  assert.match(cardsContainer.innerHTML, /Waiting for a fresh reading/);
  assert.match(cardsContainer.innerHTML, /Reset time unavailable/);
  assert.match(cardsContainer.innerHTML, /20\d{2}/);
  assert.doesNotMatch(cardsContainer.innerHTML, /Auto-start/);

  const overviewDefault = ctx.accountOverviewCardHTML('antigravity', {
    accountId: 1,
    accountName: 'default',
    capturedAt: new Date().toISOString(),
    quotas: [{ modelId: 'gemini-5h', displayName: 'Gemini 5h', usagePercent: 10, remainingPercent: 90, status: 'healthy', resetTime: future, timeUntilResetSeconds: 3600 }],
  }, 0);
  const overviewBridge = ctx.accountOverviewCardHTML('antigravity', {
    accountId: 2,
    accountName: 'Bridge Account',
    capturedAt: new Date().toISOString(),
    quotas: [{ modelId: 'gemini-5h', displayName: 'Gemini 5h', usagePercent: 50, remainingPercent: 50, status: 'warning', resetTime: past, timeUntilResetSeconds: 0, resetElapsed: true }],
  }, 1);

  assert.match(overviewDefault, /data-account-id="1"/);
  assert.match(overviewDefault, /20\d{2}/);
  assert.match(overviewBridge, /data-account-id="2"/);
  assert.match(overviewBridge, /Waiting for a fresh reading/);
  assert.doesNotMatch(overviewBridge, /Auto-start/);
});

test('Provider tabs show 5h and weekly auto-start enabled/off indicators for supported providers', () => {
  const anthTab = { dataset: { provider: 'anthropic' }, inserted: '', querySelector: () => null, insertAdjacentHTML(_p, html) { this.inserted = html; } };
  const codexTab = { dataset: { provider: 'codex' }, inserted: '', querySelector: () => null, insertAdjacentHTML(_p, html) { this.inserted = html; } };
  const agyTab = { dataset: { provider: 'antigravity' }, inserted: '', querySelector: () => null, insertAdjacentHTML(_p, html) { this.inserted = html; } };
  const ctx = makeTimingContext({
    State: {
      providerSettings: {
        anthropic: { auto_start_5h: 'on' },
        codex: { auto_start_5h: 'off', auto_start_7d: 'on' },
      },
    },
    document: {
      getElementById: () => null,
      querySelectorAll: sel => sel === '#provider-tabs .provider-tab[data-provider]' ? [anthTab, codexTab, agyTab] : [],
    },
  });
  vm.runInContext(extract('providerTabAutoStartHTML'), ctx);
  vm.runInContext(extract('syncProviderTabAutoStartIndicators'), ctx);
  ctx.syncProviderTabAutoStartIndicators();

  assert.match(anthTab.inserted, /is-on[^>]*title="Auto-start 5h: On"[^>]*>5h</);
  assert.doesNotMatch(anthTab.inserted, /7d/);
  assert.match(codexTab.inserted, /is-off[^>]*title="Auto-start 5h: Off"[^>]*>5h</);
  assert.match(codexTab.inserted, /is-on[^>]*title="Auto-start Weekly: On"[^>]*>7d</);
  assert.equal(agyTab.inserted, '');
});

test('Gemini tab and cards show 24h auto-start indicator when enabled', () => {
  const geminiTab = { dataset: { provider: 'gemini' }, inserted: '', querySelector: () => null, insertAdjacentHTML(_p, html) { this.inserted = html; } };
  const ctx = makeTimingContext({
    State: {
      providerSettings: {
        gemini: { auto_start_24h: 'on' },
      },
    },
    document: {
      getElementById: () => null,
      querySelectorAll: sel => sel === '#provider-tabs .provider-tab[data-provider]' ? [geminiTab] : [],
    },
  });
  vm.runInContext(extract('providerTabAutoStartHTML'), ctx);
  vm.runInContext(extract('syncProviderTabAutoStartIndicators'), ctx);
  vm.runInContext(extract('geminiAutoStartBadge'), ctx);
  ctx.syncProviderTabAutoStartIndicators();

  assert.match(geminiTab.inserted, /is-on[^>]*title="Auto-start 24h: On"[^>]*>24h</);
  assert.match(ctx.geminiAutoStartBadge(), /Auto-start/);
});
