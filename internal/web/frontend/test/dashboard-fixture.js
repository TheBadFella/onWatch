// The fork ships classic scripts. Run them in a shared scope, as in layout.html.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';

const source = ['fork-ui.js', 'app.js'].map(file =>
  readFileSync(resolve(process.cwd(), '..', 'static', file), 'utf8')
).join('\n');
new Function(source + '\n' + `
Object.assign(globalThis, {
  State,
  accountOverviewCardHTML,
  closeModal,
  closeProviderSettingsModal,
  fetchCodexUsage,
  fetchHistory,
  hideDetailModal,
  initNotificationCenter,
  openAntigravityModal,
  openCopilotModal,
  openProviderSettingsModal,
  renderAllProvidersView,
  renderProviderKPIHTML,
  anthropicAutoStartBadge,
  renderCodexAccountSections,
  renderCodexQuotaCards,
  renderCyclesTable,
  renderOverviewTable,
  setupProviderSelector,
  showDetailModal,
  windowQuotaSampleHTML,
});
// The card, insight, table and chart helpers test/dashboard_render.test.js drives.
Object.assign(globalThis, {
  allViewEntryIsWaiting,
  pickAnthropicAccount,
  populateAnthropicAccountMenu,
  quotaGridHeightKey,
  switchAnthropicAccount,
  requestAccountChanged,
  chartAccountLabel,
  markHistoryFailureStale,
  buildInsightCardsHTML,
  computeYMax,
  escapeHtml,
  fetchCycles,
  getQuotaDisplayName,
  legendLabelOptions,
  openProviderSettingsModal,
  renderAnthropicQuotaCards,
  renderAntigravityQuotaCards,
  renderCodexQuotaCardsForAccount,
  renderGrokQuotaCards,
  renderInsightCards,
  renderInsightsRangePills,
  renderKimiQuotaCards,
  renderMiniMaxQuotaCards,
  renderOpenCodeQuotaCards,
});
`)();
