// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

const assert = require('assert');
const path = require('path');
const URL = require('url').URL;

const defaultTimeout = 10000;
const screenshotDir = process.env.FRONTEND_INTEGRATION_SCREENSHOT_DIR || '/tmp';
const runPageLoadingText = 'Currently loading pipeline information';

const runFormSelectors = {
  description: '//label[normalize-space()="Description"]/following::*[self::textarea or self::input][1]',
  message: '#message',
  runName: '//label[starts-with(normalize-space(), "Run name")]/following::input[1]',
};

async function waitForCondition(condition, { timeout = defaultTimeout, timeoutMsg, interval } = {}) {
  const waitOptions = { timeout };
  if (timeoutMsg) {
    waitOptions.timeoutMsg = timeoutMsg;
  }
  if (interval) {
    waitOptions.interval = interval;
  }
  await browser.waitUntil(condition, waitOptions);
}

async function waitForHashPrefix(prefix, { timeout = defaultTimeout } = {}) {
  await waitForCondition(
    async () => new URL(await browser.getUrl()).hash.startsWith(prefix),
    {
      timeout,
      timeoutMsg: `expected URL hash to start with ${prefix}`,
    },
  );
}

async function pageContainsText(text) {
  return browser.execute((pageTextToFind) => {
    const pageText = document.body ? document.body.innerText : '';
    return pageText.includes(pageTextToFind);
  }, text);
}

async function isRunPageLoading() {
  return pageContainsText(runPageLoadingText);
}

async function waitForRunPageReady({
  timeout = defaultTimeout,
  requirePipelineVersion = true,
  timeoutMsg = 'expected a run creation form to load',
} = {}) {
  try {
    await waitForCondition(
      async () => {
        if (requirePipelineVersion) {
          const hash = new URL(await browser.getUrl()).hash;
          const query = hash.split('?')[1] || '';
          if (!new URLSearchParams(query).get('pipelineVersionId')) {
            return false;
          }
        }

        if (await isRunPageLoading()) {
          return false;
        }

        for (const selector of [runFormSelectors.runName, runFormSelectors.description]) {
          if (!(await isSelectorDisplayed(selector))) {
            return false;
          }
        }

        return true;
      },
      {
        timeout,
        timeoutMsg,
      },
    );
  } catch (error) {
    console.log('RUN_PAGE_LOADING', await isRunPageLoading());
    console.log('RUN_PAGE_URL', await browser.getUrl());
    await saveDebugScreenshot('run-page-ready');
    throw error;
  }

  return runFormSelectors;
}
async function getValueFromDetailsTable(key) {
  // Inspection fields expose each exact label as a term and its value as a definition.
  return $(`dt=${key}`).$('..').$('dd').getText();
}

async function clearDefaultInput() {
  await browser.keys(['Control', 'a']);
  await browser.keys('Backspace');
}

function buildTableRowSelector(rowLabel, { containerXPath = '' } = {}) {
  const rowSelector =
    '//*[@data-testid="table-row"][.//*[self::a or self::span][normalize-space()="' +
    rowLabel +
    '"]]';
  return containerXPath ? `${containerXPath}${rowSelector}` : rowSelector;
}

async function openNewExperiment({ timeout = defaultTimeout } = {}) {
  // Experiment creation belongs to the experiment list, not pipeline details.
  await $('a[aria-label="Experiments"]').click();
  await waitForHashPrefix('#/experiments', { timeout });
  await $('#newExperimentBtn').waitForDisplayed({ timeout });
  await $('#newExperimentBtn').click();
  await waitForHashPrefix('#/experiments/new', { timeout });
}

async function selectPipelineCard(pipelineName, { timeout = defaultTimeout } = {}) {
  const filterSelector = 'input[type="search"][placeholder="Search pipelines"]';
  await waitForSelectorDisplayed(filterSelector, { timeout });
  await $(filterSelector).setValue(pipelineName);

  const checkboxSelector = `[role="checkbox"][aria-label="Select pipeline ${pipelineName}"]`;
  await waitForCondition(
    async () => {
      const checkbox = await $(checkboxSelector);
      return (
        (await checkbox.isExisting()) &&
        (await checkbox.isDisplayed()) &&
        (await checkbox.isEnabled()) &&
        (await checkbox.getAttribute('aria-disabled')) !== 'true'
      );
    },
    {
      timeout,
      timeoutMsg: `expected the selection checkbox for pipeline ${pipelineName} after filtering`,
    },
  );

  const checkbox = await $(checkboxSelector);
  if ((await checkbox.getAttribute('aria-checked')) !== 'true') {
    await checkbox.click();
  }
  await waitForCondition(
    async () => (await $(checkboxSelector).getAttribute('aria-checked')) === 'true',
    { timeout, timeoutMsg: `expected pipeline ${pipelineName} to be selected` },
  );
}

async function saveDebugScreenshot(name) {
  const screenshotPath = path.join(screenshotDir, `kfp-${name}-${Date.now()}.png`);
  await browser.saveScreenshot(screenshotPath);
  console.log('DEBUG_SCREENSHOT', screenshotPath);
  return screenshotPath;
}

async function saveDebugScreenshotBestEffort(name) {
  try {
    await saveDebugScreenshot(name);
  } catch (error) {
    const message = error && error.message ? error.message : String(error);
    console.log(`Unable to save ${name} debug screenshot: ${message}`);
  }
}

async function logPipelineSelectorDiagnostics() {
  const rowCount = await browser.execute(() => document.querySelectorAll('[data-testid="table-row"]').length);
  const emptyMessage = await browser.execute(() => {
    const emptyEl = document.querySelector('.emptyMessage');
    return emptyEl ? emptyEl.textContent : null;
  });
  console.log('PIPELINE_SELECTOR_ROW_COUNT', rowCount);
  console.log('PIPELINE_SELECTOR_EMPTY_MESSAGE', emptyMessage);
}

async function selectPipelineForRun(
  pipelineName,
  { timeout = defaultTimeout, screenshotName = 'pipeline-selector' } = {},
) {
  await $('#choosePipelineBtn').waitForDisplayed({ timeout });
  await $('#choosePipelineBtn').click();

  await $('#pipelineSelectorDialog').waitForDisplayed({ timeout });
  const pipelineRowSelector = buildTableRowSelector(pipelineName, {
    containerXPath: '//*[@id="pipelineSelectorDialog"]',
  });

  try {
    await waitForCondition(
      async () => (await $(pipelineRowSelector).isExisting()),
      {
        timeout,
        timeoutMsg: `expected pipeline row for ${pipelineName} to appear`,
      },
    );
  } catch (error) {
    await logPipelineSelectorDiagnostics();
    await saveDebugScreenshot(screenshotName);
    throw error;
  }

  await $(pipelineRowSelector).click();
  await $('#usePipelineBtn').waitForEnabled({ timeout });
  await $('#usePipelineBtn').click();
  await $('#pipelineSelectorDialog').waitForDisplayed({ timeout, reverse: true });
}

// Check the route and its filter in one DOM snapshot. Hash navigation can finish
// before React replaces the previous page and its search control.
async function waitForPipelineListReady({ timeout = defaultTimeout } = {}) {
  await waitForCondition(
    () =>
      browser.execute(() => {
        if (location.hash.split('?')[0] !== '#/pipelines') return false;
        const input = document.querySelector('input[type="search"][placeholder="Search pipelines"]');
        return (
          !!input &&
          Array.from(input.labels || []).some(
            (label) => label.textContent.trim() === 'Search pipelines',
          ) &&
          input.checkVisibility({ opacityProperty: true, visibilityProperty: true })
        );
      }),
    { timeout, timeoutMsg: 'expected the Pipelines list filter to load after navigation' },
  );
}

async function waitForSelectorDisplayed(selector, { timeout = defaultTimeout } = {}) {
  // Navigation can replace an element without changing its selector.
  await waitForCondition(() => isSelectorDisplayed(selector), {
    timeout,
    timeoutMsg: `expected selector ${selector} to be displayed`,
  });
}

async function isSelectorDisplayed(selector) {
  const element = await $(selector);
  return (await element.isExisting()) && (await element.isDisplayed());
}

async function waitForGraphNodeCount(expectedCount, { timeout = defaultTimeout } = {}) {
  await waitForCondition(
    async () => (await $$('.react-flow__node-EXECUTION')).length === expectedCount,
    {
      timeout,
      timeoutMsg: `expected ${expectedCount} graph node(s) to be visible`,
    },
  );
  const nodes = await $$('.react-flow__node-EXECUTION');
  assert(
    nodes.length === expectedCount,
    `should have a ${expectedCount}-node graph, instead has: ${nodes.length}`,
  );
}

async function waitForTableRows(
  selector = '[data-testid="table-row"]',
  { timeout = defaultTimeout, timeoutMsg } = {},
) {
  await waitForCondition(
    async () => (await $$(selector)).length > 0,
    {
      timeout,
      timeoutMsg: timeoutMsg || `expected at least one table row for selector ${selector}`,
    },
  );
  return await $$(selector);
}

async function waitForLogViewerText(
  expectedText,
  { timeout = defaultTimeout, interval = 1000, screenshotName = 'log-viewer' } = {},
) {
  let lastLogsState = 'not-started';
  let lastViewerText = '';
  let lastRefreshTimestamp = 0;
  let isRefreshingLogs = false;

  try {
    await waitForCondition(
      async () => {
        if (await isSelectorDisplayed('.kfp-log-viewer[aria-label="Component logs"]')) {
          const viewerText = await $('.kfp-log-viewer[aria-label="Component logs"]').getText();
          lastViewerText = viewerText;
          if (!expectedText || viewerText.includes(expectedText)) {
            lastLogsState = 'viewer-ready';
            return true;
          }
          lastLogsState = viewerText.trim() ? 'viewer-missing-expected-text' : 'viewer-empty';
        }

        const logsPanelBusy = await isSelectorDisplayed('[role="progressbar"]');
        if (isRefreshingLogs) {
          if (logsPanelBusy) {
            lastLogsState = 'waiting-for-log-refresh-to-settle';
            return false;
          }
          isRefreshingLogs = false;
        }

        const logsFetchFailed = await pageContainsText('Failed to retrieve pod logs.');
        if (
          logsFetchFailed &&
          !isRefreshingLogs &&
          Date.now() - lastRefreshTimestamp >= interval
        ) {
          const refreshButton = await $('button=Refresh');
          if (
            (await refreshButton.isExisting()) &&
            (await refreshButton.isDisplayed()) &&
            (await refreshButton.isEnabled())
          ) {
            lastLogsState = 'refreshing-log-fetch';
            lastRefreshTimestamp = Date.now();
            isRefreshingLogs = true;
            await refreshButton.click();
            return false;
          }
        }

        if (logsPanelBusy) {
          lastLogsState = 'loading-log-viewer';
        }

        return false;
      },
      {
        timeout,
        interval,
        timeoutMsg: expectedText
          ? `expected log viewer to contain ${expectedText}`
          : 'expected log viewer to become ready',
      },
    );
  } catch (error) {
    console.log('LOG_VIEWER_LAST_STATE', lastLogsState);
    console.log('LOG_VIEWER_LAST_TEXT', lastViewerText.slice(0, 500));
    console.log('LOG_VIEWER_URL', await browser.getUrl());
    await saveDebugScreenshotBestEffort(screenshotName);
    throw error;
  }
}

function annotatePhaseError(phaseName, error) {
  if (error instanceof Error) {
    error.message = `[${phaseName}] ${error.message}`;
    return error;
  }
  return new Error(`[${phaseName}] ${String(error)}`);
}

function phaseNameToScreenshotName(phaseName) {
  return phaseName.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/(^-|-$)/g, '');
}

async function runPhase(phaseName, fn, { screenshotName } = {}) {
  console.log('TEST_PHASE', phaseName);
  try {
    return await fn();
  } catch (error) {
    try {
      await saveDebugScreenshot(screenshotName || phaseNameToScreenshotName(phaseName));
    } catch (screenshotError) {
      const screenshotMessage =
        screenshotError instanceof Error ? screenshotError.message : String(screenshotError);
      console.log('PHASE_SCREENSHOT_FAILED', phaseName, screenshotMessage);
    }
    throw annotatePhaseError(phaseName, error);
  }
}

module.exports = {
  openNewExperiment,
  buildTableRowSelector,
  clearDefaultInput,
  getValueFromDetailsTable,
  isSelectorDisplayed,
  runPhase,
  saveDebugScreenshot,
  selectPipelineCard,
  selectPipelineForRun,
  waitForCondition,
  waitForGraphNodeCount,
  waitForHashPrefix,
  waitForLogViewerText,
  waitForRunPageReady,
  waitForSelectorDisplayed,
  waitForPipelineListReady,
  waitForTableRows,
};
