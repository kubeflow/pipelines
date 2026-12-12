'use strict';

const { COMPARISON_RUN_FIXTURES } = require('./semantic-manifest');

// v4 adds per-panel matrix value proof and semantic split-timestamp normalization.
const SCENARIO_CONTRACT_SCHEMA_VERSION = 'ui-smoke-scenarios/v4';

function comparisonCategory(key) {
  if (key === 'run-details-task-logs') return 'runtime-output';
  if (
    [
      'compare-runs',
      'compare-confusion-matrix',
      'compare-roc-selection',
      'compare-html',
      'compare-markdown',
    ].includes(key)
  )
    return 'design-transition';
  return [
    'artifact-details',
    'executions-to-runs',
    'artifact-list-evolution',
    'artifact-related-tasks',
    'artifact-lineage-explorer',
  ].includes(key)
    ? 'capability-transition'
    : 'pixel-parity';
}
const GLOBAL_VISUAL_NORMALIZATION_SCHEMA_VERSION = 'ui-smoke-global-visual-normalization/v1';

const exactScope = (options = {}) => ({
  match: 'exact',
  maxReplacements: options.maxReplacements ?? null,
  maxReplacementsPerIdentifier: options.maxReplacementsPerIdentifier ?? null,
  minReplacements: options.minReplacements ?? 0,
  minReplacementsPerIdentifier: options.minReplacementsPerIdentifier ?? 0,
  selector: options.selector || '#root',
  ...(options.kinds ? { kinds: options.kinds } : {}),
  ...(options.semanticIds ? { semanticIds: options.semanticIds } : {}),
});

const exactSemanticIds = (options = {}) => ({ scopes: [exactScope(options)] });

const primaryArtifact = (artifactKey) => `run.training-1/${artifactKey}[0]`;
const primaryTask = (taskKey) => `run.training-1/${taskKey}[0]`;
const taskArtifactUriScope = (taskKey) => ({
  match: 'exact',
  maxReplacements: null,
  maxReplacementsPerIdentifier: null,
  minReplacements: 0,
  minReplacementsPerIdentifier: 0,
  selector: '#root',
  semanticIdPrefixes: [`${primaryTask(taskKey)}/`],
});
const taskPodScope = (taskKey, minReplacements = 0) => ({
  match: 'substring',
  maxReplacements: null,
  maxReplacementsPerIdentifier: null,
  minReplacements,
  minReplacementsPerIdentifier: 0,
  selector: '#root',
  semanticIdPrefixes: [`${primaryTask(taskKey)}/pod.`],
});

const TABLE_ROW_SELECTOR = '#root [data-testid="table-row"]';
const ARTIFACT_URI_NORMALIZATION = exactSemanticIds({
  kinds: ['artifact-uri'],
  minReplacements: 1,
});
const ARTIFACT_LIST_BASE_NORMALIZATION = {
  scopes: [
    exactScope({ kinds: ['artifact'], minReplacements: 1, selector: TABLE_ROW_SELECTOR }),
    exactScope({ kinds: ['artifact-uri'], minReplacements: 1, selector: TABLE_ROW_SELECTOR }),
  ],
};
const ARTIFACT_LIST_HEAD_NORMALIZATION = {
  scopes: [
    exactScope({ kinds: ['artifact'], minReplacements: 1, selector: TABLE_ROW_SELECTOR }),
    exactScope({ kinds: ['artifact-uri'], minReplacements: 1, selector: TABLE_ROW_SELECTOR }),
  ],
};
const EXECUTION_LIST_ID_NORMALIZATION = {
  scopes: [
    exactScope({ kinds: ['execution'], minReplacements: 1, selector: TABLE_ROW_SELECTOR }),
    {
      // Legacy Execution rows always render their numeric execution ID, but do not guarantee that
      // the owning run ID is visible. Normalize a visible run identity when present without making
      // that optional column part of the capture's acceptance contract.
      ...exactScope({ kinds: ['run'], minReplacements: 0, selector: TABLE_ROW_SELECTOR }),
      match: 'substring',
    },
  ],
};
const COMPARISON_RUN_ID_SCOPES = [
  {
    match: 'substring',
    maxReplacements: null,
    maxReplacementsPerIdentifier: null,
    minReplacements: 0,
    minReplacementsPerIdentifier: 0,
    selector: '#root',
    semanticIds: COMPARISON_RUN_FIXTURES,
  },
];
const COMPARISON_RUN_ID_NORMALIZATION = { scopes: COMPARISON_RUN_ID_SCOPES };
const rocComparisonColorNormalization = ({
  containerSelector = '#root',
  labelItemSelector,
  mappingStrategy,
  selector = '.recharts-line .recharts-line-curve',
}) => ({
  derivedColorScopes: [
    {
      containerSelector,
      key: 'compare-roc-series',
      labelItemSelector,
      mappingStrategy,
      maxElements: 3,
      minElements: 3,
      selector,
      semanticIds: COMPARISON_RUN_FIXTURES,
    },
  ],
  scopes: COMPARISON_RUN_ID_SCOPES,
});

const EXPECTED_CHANGES = Object.freeze({
  artifactList:
    'The grouped MLMD artifact view is replaced by the native Artifact API-backed list. Grouping, row order, and cardinality are not one-to-one; rows are not synthetically reordered or hidden for comparison.',
  artifactRelationships:
    'The MLMD Lineage Explorer is replaced by native producing and consuming task relationships.',
  executions: 'The removed Executions surface redirects to the replacement Runs experience.',
  navigation:
    'The Executions sidebar entry is intentionally removed; semantic full-stack base captures hide only that entry so the remaining navigation stays visually comparable.',
  nativeRuntime:
    'MLMD-backed runtime presentation is replaced by native Task and Artifact API presentation.',
});

const GLOBAL_VISUAL_NORMALIZATIONS = Object.freeze([
  Object.freeze({
    expectedChange: EXPECTED_CHANGES.navigation,
    key: 'executions-navigation-removal',
    revisions: Object.freeze({
      base: Object.freeze({ expectedMatches: 1, operation: 'hide' }),
      head: Object.freeze({ expectedMatches: 0, operation: 'assert-absent' }),
    }),
    selector: '#executionsBtn',
  }),
]);

function globalExpectedChangeAnnotation(scenarioExpectedChange = null) {
  return {
    global: GLOBAL_VISUAL_NORMALIZATIONS.map(({ expectedChange, key }) => ({
      expectedChange,
      key,
    })),
    ...(scenarioExpectedChange ? { scenario: scenarioExpectedChange } : {}),
  };
}

function getGlobalVisualNormalizationContract(revisionRole) {
  if (revisionRole !== 'base' && revisionRole !== 'head') {
    throw new Error('Global visual normalization requires revisionRole base or head.');
  }
  return {
    rules: GLOBAL_VISUAL_NORMALIZATIONS.map((rule) => ({
      expectedChange: rule.expectedChange,
      expectedMatches: rule.revisions[revisionRole].expectedMatches,
      key: rule.key,
      operation: rule.revisions[revisionRole].operation,
      selector: rule.selector,
    })),
    schemaVersion: GLOBAL_VISUAL_NORMALIZATION_SCHEMA_VERSION,
  };
}

function seededListReady() {
  const hasError = !!document.querySelector('[role="alert"]');
  const isLoading =
    document.querySelectorAll('[role="circularprogress"], .MuiCircularProgress-root').length > 0;
  const hasRows =
    document.querySelectorAll('[data-testid="table-row"]').length > 0 ||
    document.querySelectorAll('table tbody tr').length > 0 ||
    document.querySelectorAll('[class*="tableRow"]').length > 0;
  return !hasError && !isLoading && hasRows;
}

function executionRedirectReady(allowLegacy = false) {
  if (allowLegacy && !/^#\/runs(?:[/?]|$)/.test(globalThis.location?.hash || '')) {
    return (
      !document.querySelector('[role="alert"]') &&
      (document.querySelectorAll('[class*="tableRow"]').length > 0 ||
        document.body.innerText.includes('No executions found.'))
    );
  }
  const unexpectedAlert = Array.from(document.querySelectorAll('[role="alert"]')).some(
    (alert) =>
      !(
        alert.matches('.MuiAlert-colorInfo, .MuiAlert-standardInfo') &&
        alert.textContent.startsWith('Execution pages have moved to Runs and task details.')
      ),
  );
  const loading = document.querySelectorAll(
    '[role="circularprogress"], .MuiCircularProgress-root',
  ).length;
  const rows = document.querySelectorAll(
    '[data-testid="table-row"], table tbody tr, [class*="tableRow"]',
  ).length;
  const empty = allowLegacy && document.body.innerText.includes('No available runs found.');
  return !unexpectedAlert && !loading && (rows > 0 || empty);
}

function nativeLineageReady() {
  const graph = document.querySelector('[aria-label="Lineage graph"]');
  if (!graph) return false;
  const bounds = graph.getBoundingClientRect();
  // Marker definitions are not rendered edges; horizontal SVG paths can legitimately have
  // zero-height bounding boxes, so assert graph visibility and actual edge geometry separately.
  return (
    bounds.width > 0 &&
    bounds.height > 0 &&
    Array.from(graph.querySelectorAll('path[data-from][data-to]')).some((edge) =>
      /^M.+C/.test(edge.getAttribute('d') || ''),
    )
  );
}

function legacyExecutionListReady() {
  const hasError = !!document.querySelector('[role="alert"]');
  const isLoading =
    document.querySelectorAll('[role="circularprogress"], .MuiCircularProgress-root').length > 0;
  const rows = Array.from(document.querySelectorAll('[data-testid="table-row"]'));
  return (
    !hasError &&
    !isLoading &&
    rows.some((row) => {
      const executionId = row.getAttribute('data-row-id') || '';
      return /^[1-9]\d*$/.test(executionId);
    })
  );
}

function graphReady() {
  const legacyNodes = document.querySelectorAll('.graphNode');
  if (legacyNodes.length > 0) return true;
  const flowNodes = Array.from(document.querySelectorAll('.react-flow__node'));
  return (
    flowNodes.length > 0 &&
    flowNodes.every((node) => getComputedStyle(node).visibility !== 'hidden')
  );
}

function scalarMetricsReady() {
  const text = document.body.innerText;
  return (
    !text.includes('no Scalar Metrics') &&
    !text.includes('no scalar metrics') &&
    text.includes('accuracy') &&
    text.includes('loss')
  );
}

function rocReady() {
  const text = document.body.innerText;
  return (
    !text.includes('no ROC') &&
    !text.includes('No ROC') &&
    !!document.querySelector('.recharts-wrapper .recharts-line-curve, .rv-xy-plot')
  );
}

function threeSelectedRocCurvesReady() {
  return (
    document.querySelectorAll(
      '[aria-label="Selected ROC curve provenance"] > :is(li, [role="listitem"])',
    ).length === 3
  );
}

function baseV2ComparisonRocReady() {
  // This predicate is serialized into the browser, so keep its expected fixture cardinality local.
  const expectedSeriesCount = 3;
  const curves = document.querySelectorAll('#root .recharts-line .recharts-line-curve');
  const labeledRows = document.querySelectorAll(
    '#root [data-testid="table-row"]:has([style*="background-color"])',
  );
  return curves.length === expectedSeriesCount && labeledRows.length === expectedSeriesCount;
}

function legacyLineageReady() {
  const explorer = document.querySelector('.LineageExplorer');
  return (
    !!explorer &&
    !explorer.querySelector('[role="circularprogress"], .MuiCircularProgress-root') &&
    !!explorer.querySelector('[data-testid="card-row"]')
  );
}

const waitForList = Object.freeze([{ type: 'waitForFunction', predicate: seededListReady }]);
const waitForGraph = Object.freeze([{ type: 'waitForFunction', predicate: graphReady }]);

const nodeSelector = (name) =>
  `.react-flow__node:has-text("${name}"), .graphNode:has-text("${name}")`;
const nodeDataSelector = (name, testId) =>
  `.react-flow__node:has-text("${name}") [data-testid="${testId}"], ` +
  `.graphNode:has-text("${name}") [data-testid="${testId}"]`;
const tabSelector = (name) => `[role="tab"]:has-text("${name}"), button:has-text("${name}")`;
const waitForSelectedTab = (name) => ({
  type: 'waitForSelectedTab',
  selector: '[role="tab"], button',
  text: name,
});
const fitGraphAction = Object.freeze({
  type: 'click',
  selector: '.react-flow__controls-fitview',
});
const waitForHydratedGraph = Object.freeze([
  ...waitForGraph,
  {
    type: 'waitForSelector',
    selector: nodeDataSelector('write-metrics', 'execution-icon-active'),
  },
  {
    type: 'waitForSelector',
    selector: nodeDataSelector('scalar_metrics', 'artifact-icon-live'),
  },
]);

const taskPanelActions = (taskName, tabName, extraActions = []) => [
  ...waitForGraph,
  { type: 'waitForSelector', selector: nodeDataSelector(taskName, 'execution-icon-active') },
  { type: 'click', selector: nodeSelector(taskName) },
  { type: 'waitForSelector', selector: '[aria-label="close"]' },
  ...(tabName ? [{ type: 'click', selector: tabSelector(tabName) }] : []),
  ...(tabName ? [waitForSelectedTab(tabName)] : []),
  fitGraphAction,
  { type: 'centerGraphNode', selector: nodeSelector(taskName) },
  ...extraActions,
];

const enteredSubgraphActions = (taskName, childName, iterationName) => [
  ...waitForGraph,
  { type: 'click', selector: nodeDataSelector(taskName, 'expand-button') },
  ...(iterationName
    ? [{ type: 'click', selector: nodeDataSelector(iterationName, 'expand-button') }]
    : []),
  { type: 'waitForSelector', selector: nodeDataSelector(childName, 'execution-icon-active') },
  { type: 'assertAbsent', selector: nodeDataSelector('write-metrics', 'execution-icon-active') },
  fitGraphAction,
];

// Native groups expand inline; root context stays visible. Start from a known
// collapsed state so automatic expansion and saved preferences cannot invert clicks.
const expandedNativeSubgraphActions = (taskName, childName, iterationName) => [
  ...waitForGraph,
  { type: 'click', selector: 'button[aria-label="Collapse all"]' },
  { type: 'click', selector: `button[aria-label="Expand ${taskName}"][aria-expanded="false"]` },
  ...(iterationName
    ? [
        {
          type: 'click',
          selector: `button[aria-label="Expand ${iterationName}"][aria-expanded="false"]`,
        },
      ]
    : []),
  { type: 'waitForSelector', selector: nodeDataSelector(childName, 'execution-icon-active') },
  { type: 'waitForSelector', selector: nodeDataSelector('write-metrics', 'execution-icon-active') },
  {
    type: 'waitForSelector',
    selector: `button[aria-label="Collapse ${taskName}"][aria-expanded="true"]`,
  },
  fitGraphAction,
];

const collapseComparisonContext = [
  ...['Run overview', 'Parameters'].map((name) => ({
    type: 'click',
    selector: `button[title="Expand/Collapse this section"]:has-text("${name}")`,
  })),
];

const artifactVisualizationActions = (artifactKey, readyAction) => [
  ...waitForGraph,
  { type: 'waitForSelector', selector: nodeDataSelector(artifactKey, 'artifact-icon-live') },
  { type: 'click', selector: nodeSelector(artifactKey) },
  { type: 'waitForSelector', selector: '[aria-label="close"]' },
  { type: 'click', selector: tabSelector('Visualization') },
  readyAction,
];

// The legacy submenu also has the dropdownMenu class. A hover can insert its
// items between the top-level runs, so never select a run by DOM position.
const baseComparisonSelection = (kind, ordinal, runLabel) => {
  const run = `ul[class*="dropdownMenu"] > li:has(> span:text-is("${runLabel}"))`;
  const artifact = `${run} > ul[class*="dropdownSubmenu"] > li`;
  return [
    { type: 'click', selector: `button:has-text("Choose a ${ordinal} ${kind} artifact")` },
    { type: 'hover', selector: run },
    { type: 'waitForSelector', selector: artifact },
    { type: 'click', selector: artifact },
    { type: 'waitForSelector', selector: `button:has-text("${runLabel}")` },
  ];
};

const comparisonReportsReady = (kind) => ({
  type: 'waitForComparisonReports',
  selector: kind === 'HTML' ? 'iframe' : '.markdown-viewer',
  runLabels: ['UI Smoke Training Run 1', 'UI Smoke Training Run 2'],
});

const baseFileComparisonActions = (kind) => [
  { type: 'waitForFunction', predicate: seededListReady },
  { type: 'click', selector: tabSelector(kind) },
  waitForSelectedTab(kind),
  ...baseComparisonSelection(kind, 'first', 'UI Smoke Training Run 1'),
  ...baseComparisonSelection(kind, 'second', 'UI Smoke Training Run 2'),
  comparisonReportsReady(kind),
  ...collapseComparisonContext,
];

const headComparisonSelection = (label, runLabel) => [
  { type: 'click', selector: `[aria-label="${label} comparison artifact"]` },
  {
    // The fixed footer can overlap the selected menu item on short screens.
    type: 'press',
    key: 'Enter',
    selector: `[role="option"]:not(:has-text("Choose an artifact")):has-text("${runLabel}")`,
  },
  {
    type: 'waitForSelector',
    selector: `[aria-label="${label} comparison artifact"]:has-text("${runLabel}")`,
  },
];

const headFileComparisonActions = (kind) => [
  { type: 'waitForFunction', predicate: seededListReady },
  { type: 'click', selector: tabSelector(kind) },
  waitForSelectedTab(kind),
  ...headComparisonSelection('First', 'UI Smoke Training Run 1'),
  ...headComparisonSelection('Second', 'UI Smoke Training Run 2'),
  comparisonReportsReady(kind),
  ...collapseComparisonContext,
];

// Check values inside each actual matrix table, in panel order. Merely seeing both labels
// cannot detect a stale viewer that reuses the first run's data in the second panel.
function comparisonMatricesReady() {
  // ConfusionMatrix places the predicted-positive row first and transposes logged rows.
  const expected = [
    [8, 47, 42, 3],
    [12, 43, 38, 7],
  ];
  const tables = Array.from(document.querySelectorAll('#root table')).filter(
    (table) =>
      // Legacy Compare wraps both viewers in a layout table. Only the leaf matrix tables
      // contain one panel's cells; counting ancestors would reject correctly rendered pairs.
      !table.querySelector('table') &&
      table.textContent.includes('predicted-negative') &&
      table.getBoundingClientRect().width > 0,
  );
  return (
    tables.length === expected.length &&
    tables.every((table, index) => {
      const cells = Array.from(table.querySelectorAll('td'))
        .map((cell) => cell.textContent.trim())
        .filter((text) => /^\d+$/.test(text))
        .map(Number);
      return JSON.stringify(cells) === JSON.stringify(expected[index]);
    })
  );
}

function runMatrixReady() {
  const tables = Array.from(document.querySelectorAll('#root table')).filter(
    (table) => !table.querySelector('table') && table.textContent.includes('predicted-negative'),
  );
  return (
    tables.length === 1 &&
    JSON.stringify(
      Array.from(tables[0].querySelectorAll('td'))
        .map((cell) => cell.textContent.trim())
        .filter((text) => /^\d+$/.test(text))
        .map(Number),
    ) === JSON.stringify([8, 47, 42, 3])
  );
}

const SEMANTIC_SCENARIOS = Object.freeze([
  {
    key: 'executions-to-runs',
    title: 'Legacy Executions to Runs',
    expectedChange: EXPECTED_CHANGES.executions,
    revisions: {
      base: {
        path: '/#/executions',
        routeExpectation: { kind: 'direct', path: '/executions' },
        semanticIdNormalization: EXECUTION_LIST_ID_NORMALIZATION,
        waitFor: '#root',
        actions: [{ type: 'waitForFunction', predicate: legacyExecutionListReady }],
      },
      head: {
        path: '/#/executions',
        routeExpectation: { kind: 'expected-removal', path: '/runs' },
        waitFor: '#root',
        actions: [
          { type: 'waitForFunction', predicate: executionRedirectReady },
          { type: 'waitForText', text: 'Execution pages have moved to Runs and task details.' },
          {
            type: 'assertAbsent',
            selector: '#executionsBtn, a[href="/executions"]',
            failureValidity: 'ui_rendering_failure',
          },
        ],
      },
    },
  },
  {
    key: 'artifact-list-evolution',
    title: 'Grouped legacy Artifacts to native Artifact list',
    expectedChange: EXPECTED_CHANGES.artifactList,
    revisions: {
      base: {
        path: '/#/artifacts',
        routeExpectation: { kind: 'direct', path: '/artifacts' },
        semanticIdNormalization: ARTIFACT_LIST_BASE_NORMALIZATION,
        waitFor: '#root',
        actions: waitForList,
      },
      head: {
        path: '/#/artifacts',
        routeExpectation: { kind: 'direct', path: '/artifacts' },
        semanticIdNormalization: ARTIFACT_LIST_HEAD_NORMALIZATION,
        waitFor: '#root',
        actions: waitForList,
      },
    },
  },
  {
    key: 'run-details-rich-graph',
    title: 'Run Details rich topology graph',
    requires: ['richRunId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: waitForHydratedGraph,
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: waitForHydratedGraph,
      },
    },
  },
  {
    key: 'run-details-task-panel',
    title: 'Run Details task panel',
    requires: ['richRunId', 'writeMetricsTaskId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: ARTIFACT_URI_NORMALIZATION,
        waitFor: '#root',
        actions: taskPanelActions('write-metrics', 'Input/Output'),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: ARTIFACT_URI_NORMALIZATION,
        waitFor: '#root',
        actions: taskPanelActions('write-metrics', 'Input/Output'),
      },
    },
  },
  {
    key: 'run-details-task-logs',
    title: 'Run Details task logs',
    requires: ['richRunId', 'retryTaskId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: taskPanelActions('retry-once', 'Logs', [
          { type: 'waitForText', text: 'retry completed' },
        ]),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: taskPanelActions('retry-once', 'Logs', [
          { type: 'waitForText', text: 'retry completed' },
        ]),
      },
    },
  },
  {
    key: 'run-details-scalar-metrics',
    title: 'Run Details scalar metrics',
    requires: ['richRunId', 'scalarArtifactId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('scalar_metrics', {
          type: 'waitForFunction',
          predicate: scalarMetricsReady,
        }),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('scalar_metrics', {
          type: 'waitForFunction',
          predicate: scalarMetricsReady,
        }),
      },
    },
  },
  {
    key: 'run-details-html',
    // Additional full-viewer evidence; requested viewport captures remain required as layout evidence.
    minimumCaptureWidth: 2200,
    minimumCaptureHeight: 1200,
    captureRegion: { selector: 'iframe', minCount: 1 },
    title: 'Run Details HTML visualization',
    requires: ['richRunId', 'htmlArtifactId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('html_report', {
          type: 'waitForFrameText',
          text: 'UI Smoke HTML Report',
        }),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('html_report', {
          type: 'waitForFrameText',
          text: 'UI Smoke HTML Report',
        }),
      },
    },
  },
  {
    key: 'run-details-markdown',
    title: 'Run Details Markdown visualization',
    requires: ['richRunId', 'markdownArtifactId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('markdown_report', {
          type: 'waitForText',
          text: 'UI Smoke Markdown Report',
        }),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('markdown_report', {
          type: 'waitForText',
          text: 'UI Smoke Markdown Report',
        }),
      },
    },
  },
  {
    key: 'run-details-roc',
    // The 800px chart has 120px horizontal padding in a half-width panel beside the 220px nav.
    minimumCaptureWidth: 2200,
    minimumCaptureHeight: 1200,
    captureRegion: { selector: '.recharts-wrapper', minCount: 1 },
    title: 'Run Details ROC visualization',
    requires: ['richRunId', 'rocArtifactId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('roc_curve', {
          type: 'waitForFunction',
          predicate: rocReady,
        }),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        waitFor: '#root',
        actions: artifactVisualizationActions('roc_curve', {
          type: 'waitForFunction',
          predicate: rocReady,
        }),
      },
    },
  },
  {
    key: 'run-details-confusion-matrix',
    captureRegion: {
      selector: '#root div:has(> table td[style*="background-color"])',
      minCount: 1,
      scrollIntoView: true,
      includeDescendants: 'td, th',
    },
    title: 'Run Details confusion matrix',
    requires: ['richRunId', 'rocArtifactId'],
    revisions: Object.fromEntries(
      ['base', 'head'].map((role) => [
        role,
        {
          path: '/#/runs/details/{seed.richRunId}',
          routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
          waitFor: '#root',
          actions: [
            ...artifactVisualizationActions('roc_curve', {
              type: 'waitForText',
              text: 'predicted-negative',
            }),
            { type: 'waitForFunction', predicate: runMatrixReady },
          ],
        },
      ]),
    ),
  },
  {
    key: 'compare-confusion-matrix',
    captureRegion: {
      selector: '#root table:not(:has(table)):has(td[style*="background-color"])',
      minCount: 2,
      // The legacy footer rotates an empty 150px spacer beyond the scroll container.
      // Check every data cell and populated header, without measuring that spacer.
      includeDescendants: 'td, th:not(:empty)',
      scrollIntoView: true,
    },
    title: 'Compare confusion matrices',
    minimumCaptureHeight: 1200,
    requires: ['compareRunlist'],
    revisions: Object.fromEntries(
      ['base', 'head'].map((role) => [
        role,
        {
          path: '/#/compare?runlist={seed.compareRunlist}',
          routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
          waitFor: '#root',
          actions: [
            { type: 'waitForFunction', predicate: seededListReady },
            ...(role === 'head'
              ? [{ type: 'click', selector: tabSelector('Classification Metrics') }]
              : []),
            {
              type: 'click',
              selector: tabSelector(role === 'head' ? 'Confusion matrix' : 'Confusion Matrix'),
            },
            ...(role === 'head'
              ? [
                  ...headComparisonSelection('First', 'UI Smoke Training Run 1'),
                  ...headComparisonSelection('Second', 'UI Smoke Training Run 2'),
                ]
              : [
                  ...baseComparisonSelection(
                    'Confusion Matrix',
                    'first',
                    'UI Smoke Training Run 1',
                  ),
                  ...baseComparisonSelection(
                    'Confusion Matrix',
                    'second',
                    'UI Smoke Training Run 2',
                  ),
                ]),
            { type: 'waitForText', text: 'predicted-negative', minCount: 2 },
            { type: 'waitForFunction', predicate: comparisonMatricesReady },
            ...collapseComparisonContext,
          ],
        },
      ]),
    ),
  },
  {
    key: 'compare-runs',
    title: 'Compare runs and scalar metrics',
    requires: ['compareRunlist'],
    revisions: {
      base: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: COMPARISON_RUN_ID_NORMALIZATION,
        waitFor: '#root',
        actions: [
          { type: 'waitForFunction', predicate: seededListReady },
          { type: 'waitForFunction', predicate: scalarMetricsReady },
        ],
      },
      head: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: COMPARISON_RUN_ID_NORMALIZATION,
        waitFor: '#root',
        actions: [
          { type: 'waitForFunction', predicate: seededListReady },
          { type: 'waitForFunction', predicate: scalarMetricsReady },
        ],
      },
    },
  },
  {
    key: 'compare-roc-selection',
    minimumCaptureHeight: 1200,
    captureRegion: { selector: '.recharts-wrapper', minCount: 1 },
    title: 'Compare ROC curve selections',
    requires: ['compareRunlist'],
    expectedChange: 'ROC Curve is consolidated into the native Classification Metrics tab.',
    revisions: {
      base: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: rocComparisonColorNormalization({
          containerSelector: '#root',
          labelItemSelector: '#root [data-testid="table-row"]:has([style*="background-color"])',
          mappingStrategy: 'color-backed-labels',
          selector: '#root .recharts-line .recharts-line-curve',
        }),
        waitFor: '#root',
        actions: [
          { type: 'waitForFunction', predicate: seededListReady },
          { type: 'click', selector: tabSelector('ROC Curve') },
          { type: 'waitForFunction', predicate: baseV2ComparisonRocReady },
          ...collapseComparisonContext,
        ],
      },
      head: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: rocComparisonColorNormalization({
          labelItemSelector:
            '#root [aria-label="Selected ROC curve provenance"] > :is(li, [role="listitem"])',
          mappingStrategy: 'ordered-label-cards',
        }),
        captureRegion: {
          selector:
            '.recharts-wrapper, #root [aria-label="Selected ROC curve provenance"] > :is(li, [role="listitem"])',
          minCount: 4,
          includeDescendants: 'span',
          alwaysRequireFullVisibility: true,
        },
        waitFor: '#root',
        actions: [
          { type: 'waitForFunction', predicate: seededListReady },
          { type: 'click', selector: tabSelector('Classification Metrics') },
          { type: 'waitForSelector', selector: '[aria-label="ROC curves"]' },
          { type: 'waitForFunction', predicate: threeSelectedRocCurvesReady },
          { type: 'waitForFunction', predicate: rocReady },
          {
            type: 'click',
            selector: 'button:has-text("Expand ROC chart")',
            minimumViewportHeight: 1200,
          },
          {
            type: 'waitForSelector',
            selector: 'button[aria-expanded="true"]:has-text("Compact ROC chart")',
            minimumViewportHeight: 1200,
          },
          ...collapseComparisonContext,
        ],
      },
    },
  },
  {
    key: 'compare-html',
    minimumCaptureHeight: 1200,
    captureRegion: { selector: 'iframe', minCount: 2 },
    title: 'Compare HTML reports',
    requires: ['compareRunlist', 'htmlArtifactId'],
    revisions: {
      base: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: COMPARISON_RUN_ID_NORMALIZATION,
        waitFor: '#root',
        actions: baseFileComparisonActions('HTML'),
      },
      head: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: COMPARISON_RUN_ID_NORMALIZATION,
        waitFor: '#root',
        actions: headFileComparisonActions('HTML'),
      },
    },
  },
  {
    key: 'compare-markdown',
    minimumCaptureHeight: 1200,
    captureRegion: { selector: '.markdown-viewer', minCount: 2 },
    title: 'Compare Markdown reports',
    requires: ['compareRunlist', 'markdownArtifactId'],
    revisions: {
      base: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: COMPARISON_RUN_ID_NORMALIZATION,
        waitFor: '#root',
        actions: baseFileComparisonActions('Markdown'),
      },
      head: {
        path: '/#/compare?runlist={seed.compareRunlist}',
        routeExpectation: { kind: 'direct', path: '/compare?runlist={seed.compareRunlist}' },
        semanticIdNormalization: COMPARISON_RUN_ID_NORMALIZATION,
        waitFor: '#root',
        actions: headFileComparisonActions('Markdown'),
      },
    },
  },
  {
    key: 'artifact-details',
    title: 'Artifact Details',
    requires: ['htmlArtifactId'],
    expectedChange:
      'The legacy Artifact Details page is metadata-only and has no HTML iframe. The native page adds an HTML preview; the empty lower region on base is not a viewer loading failure.',
    revisions: {
      base: {
        path: '/#/artifacts/{seed.htmlArtifactId}',
        routeExpectation: { kind: 'direct', path: '/artifacts/{seed.htmlArtifactId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 0,
              maxReplacementsPerIdentifier: 0,
              semanticIds: [primaryArtifact('artifact.html-report')],
            }),
            exactScope({
              maxReplacements: 1,
              maxReplacementsPerIdentifier: 1,
              minReplacements: 1,
              minReplacementsPerIdentifier: 1,
              semanticIds: [`${primaryArtifact('artifact.html-report')}/uri`],
            }),
          ],
        },
        waitFor: '#root',
        actions: [
          { type: 'waitForText', text: 'Overview' },
          { type: 'waitForText', text: 'URI' },
          { type: 'waitForText', text: 'html_report' },
        ],
      },
      head: {
        path: '/#/artifacts/{seed.htmlArtifactId}',
        routeExpectation: { kind: 'direct', path: '/artifacts/{seed.htmlArtifactId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 1,
              maxReplacementsPerIdentifier: 1,
              minReplacements: 1,
              minReplacementsPerIdentifier: 1,
              semanticIds: [primaryArtifact('artifact.html-report')],
            }),
            // ArtifactPreview retains the URI in both its download link and its
            // Full URI disclosure. Bind each location independently and exactly.
            ...['#root a[download]', '#root details code'].map((selector) =>
              exactScope({
                selector,
                maxReplacements: 1,
                maxReplacementsPerIdentifier: 1,
                minReplacements: 1,
                minReplacementsPerIdentifier: 1,
                semanticIds: [`${primaryArtifact('artifact.html-report')}/uri`],
              }),
            ),
          ],
        },
        waitFor: '#root',
        actions: [
          { type: 'waitForText', text: 'Artifact details' },
          { type: 'waitForText', text: 'html_report' },
          { type: 'waitForFrameText', text: 'UI Smoke HTML Report' },
        ],
      },
    },
  },
  {
    key: 'artifact-lineage-explorer',
    title: 'Artifact lineage graph',
    requires: ['relatedArtifactId'],
    expectedChange:
      'Legacy MLMD lineage is replaced by a bounded native artifact/task neighborhood graph.',
    revisions: {
      base: {
        path: '/#/artifacts/{seed.relatedArtifactId}',
        routeExpectation: { kind: 'direct', path: '/artifacts/{seed.relatedArtifactId}' },
        waitFor: '#root',
        actions: [
          { type: 'click', selector: tabSelector('Lineage Explorer') },
          { type: 'waitForFunction', predicate: legacyLineageReady },
          { type: 'waitForText', text: 'write-metrics' },
          { type: 'waitForText', text: 'consume-metrics' },
        ],
      },
      head: {
        path: '/#/artifacts/{seed.relatedArtifactId}/explorer',
        routeExpectation: { kind: 'direct', path: '/artifacts/{seed.relatedArtifactId}/explorer' },
        waitFor: '#root',
        actions: [
          { type: 'waitForFunction', predicate: nativeLineageReady },
          { type: 'waitForText', text: 'write-metrics' },
          { type: 'waitForText', text: 'consume-metrics' },
          { type: 'waitForText', text: 'executor-logs' },
        ],
      },
    },
  },
  {
    key: 'artifact-related-tasks',
    title: 'Artifact relationships',
    requires: ['consumeMetricsTaskId', 'relatedArtifactId', 'richRunId', 'writeMetricsTaskId'],
    expectedChange: EXPECTED_CHANGES.artifactRelationships,
    revisions: {
      base: {
        path: '/#/artifacts/{seed.relatedArtifactId}',
        routeExpectation: { kind: 'direct', path: '/artifacts/{seed.relatedArtifactId}' },
        semanticIdNormalization: { scopes: [] },
        waitFor: '#root',
        actions: [
          { type: 'click', selector: tabSelector('Lineage Explorer') },
          { type: 'waitForFunction', predicate: legacyLineageReady },
          { type: 'waitForText', text: 'write-metrics' },
          { type: 'waitForText', text: 'consume-metrics' },
        ],
      },
      head: {
        path: '/#/artifacts/{seed.relatedArtifactId}/lineage',
        routeExpectation: { kind: 'direct', path: '/artifacts/{seed.relatedArtifactId}/lineage' },
        semanticIdNormalization: {
          scopes: [
            {
              match: 'substring',
              maxReplacements: 8,
              maxReplacementsPerIdentifier: 4,
              minReplacements: 0,
              minReplacementsPerIdentifier: 0,
              selector: '#root [data-testid="table-row"]',
              semanticIds: [
                'run.training-1',
                primaryTask('task.write-metrics'),
                primaryTask('task.consume-metrics'),
              ],
            },
          ],
        },
        waitFor: '#root',
        actions: [
          { type: 'waitForText', text: 'Related tasks' },
          { type: 'waitForText', text: 'Producing and consuming tasks' },
          { type: 'waitForText', text: 'Produced as scalar_metrics' },
          { type: 'waitForText', text: 'Consumed as metrics' },
          { type: 'waitForText', text: 'UI Smoke Training Run 1' },
          { type: 'waitForText', text: 'write-metrics' },
          { type: 'waitForText', text: 'consume-metrics' },
        ],
      },
    },
  },
  {
    key: 'topology-retried-task',
    title: 'Retried task topology',
    requires: ['richRunId', 'retryTaskId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 0,
              maxReplacementsPerIdentifier: 0,
              semanticIds: [primaryTask('task.retry-once')],
            }),
            taskArtifactUriScope('task.retry-once'),
          ],
        },
        waitFor: '#root',
        actions: taskPanelActions('retry-once', 'Task Details'),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 1,
              maxReplacementsPerIdentifier: 1,
              minReplacements: 1,
              minReplacementsPerIdentifier: 1,
              semanticIds: [primaryTask('task.retry-once')],
            }),
            taskPodScope('task.retry-once', 4),
            exactScope({ kinds: ['task'] }),
          ],
        },
        waitFor: '#root',
        actions: taskPanelActions('retry-once', 'Task Details'),
      },
    },
  },
  {
    key: 'topology-parallel-for',
    title: 'ParallelFor topology',
    requires: ['richRunId', 'parallelTaskId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 0,
              maxReplacementsPerIdentifier: 0,
              semanticIds: [primaryTask('task.parallel-loop')],
            }),
            exactScope({
              semanticIds: [primaryTask('task.loop-worker'), 'run.training-1/task.loop-worker[1]'],
            }),
            taskArtifactUriScope('task.parallel-loop'),
          ],
        },
        waitFor: '#root',
        actions: enteredSubgraphActions('parallel-loop', 'loop-worker', 'parallel-loop.0'),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 1,
              maxReplacementsPerIdentifier: 1,
              semanticIds: [primaryTask('task.parallel-loop')],
            }),
            exactScope({
              semanticIds: [primaryTask('task.loop-worker'), 'run.training-1/task.loop-worker[1]'],
            }),
            taskPodScope('task.parallel-loop'),
            exactScope({ kinds: ['task'] }),
          ],
        },
        waitFor: '#root',
        actions: expandedNativeSubgraphActions(
          'parallel-loop (Loop)',
          'loop-worker',
          'parallel-loop.0',
        ),
      },
    },
  },
  {
    key: 'topology-nested-dag',
    title: 'Nested DAG topology',
    requires: ['richRunId', 'nestedDagTaskId'],
    expectedChange: EXPECTED_CHANGES.nativeRuntime,
    revisions: {
      base: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 0,
              maxReplacementsPerIdentifier: 0,
              semanticIds: [primaryTask('task.nested-dag')],
            }),
            taskArtifactUriScope('task.nested-dag'),
          ],
        },
        waitFor: '#root',
        actions: enteredSubgraphActions('nested-dag', 'nested-worker'),
      },
      head: {
        path: '/#/runs/details/{seed.richRunId}',
        routeExpectation: { kind: 'direct', path: '/runs/details/{seed.richRunId}' },
        semanticIdNormalization: {
          scopes: [
            exactScope({
              maxReplacements: 1,
              maxReplacementsPerIdentifier: 1,
              semanticIds: [primaryTask('task.nested-dag')],
            }),
            taskPodScope('task.nested-dag'),
            exactScope({ kinds: ['task'] }),
          ],
        },
        waitFor: '#root',
        actions: expandedNativeSubgraphActions('nested-dag', 'nested-worker'),
      },
    },
  },
]);

function resolveTemplates(value, seedValues) {
  if (typeof value === 'string') {
    return value.replace(/\{seed\.([a-zA-Z0-9_]+)\}/g, (match, key) => {
      const replacement = seedValues?.[key];
      return replacement === undefined || replacement === null || replacement === ''
        ? match
        : String(replacement);
    });
  }
  if (Array.isArray(value)) return value.map((entry) => resolveTemplates(entry, seedValues));
  if (!value || typeof value !== 'object') return value;
  return Object.fromEntries(
    Object.entries(value).map(([key, entry]) => [key, resolveTemplates(entry, seedValues)]),
  );
}

function resolveSemanticScenarios(revisionRole, seedValues, scenarios = SEMANTIC_SCENARIOS) {
  if (revisionRole !== 'base' && revisionRole !== 'head') {
    throw new Error('Semantic scenarios require revisionRole base or head.');
  }
  return scenarios.map((scenario) => {
    const variant = scenario.revisions?.[revisionRole];
    if (!variant) throw new Error(`Scenario ${scenario.key} has no ${revisionRole} definition.`);
    const missingFixtures = (scenario.requires || []).filter((key) => !seedValues?.[key]);
    return resolveTemplates(
      {
        ...variant,
        ...(scenario.minimumCaptureWidth
          ? { minimumCaptureWidth: scenario.minimumCaptureWidth }
          : {}),
        ...(scenario.minimumCaptureHeight
          ? { minimumCaptureHeight: scenario.minimumCaptureHeight }
          : {}),
        ...(scenario.captureRegion || variant.captureRegion
          ? { captureRegion: variant.captureRegion || scenario.captureRegion }
          : {}),
        expectedChange: globalExpectedChangeAnnotation(scenario.expectedChange || null),
        missingFixtures,
        name: scenario.key,
        required: scenario.required !== false,
        scenarioContractSchemaVersion: SCENARIO_CONTRACT_SCHEMA_VERSION,
        scenarioTitle: scenario.title,
        semanticScenario: scenario.key,
      },
      seedValues,
    );
  });
}

function getSemanticScenarioCatalog(scenarios = SEMANTIC_SCENARIOS) {
  return scenarios.map((scenario) => ({
    expectedChange: globalExpectedChangeAnnotation(scenario.expectedChange || null),
    required: scenario.required !== false,
    scenarioTitle: scenario.title,
    semanticScenario: scenario.key,
  }));
}

function getSemanticIdNormalizationContract(
  revisionRole,
  semanticScenario,
  scenarios = SEMANTIC_SCENARIOS,
) {
  if (revisionRole !== 'base' && revisionRole !== 'head') {
    throw new Error('Semantic ID normalization contracts require revisionRole base or head.');
  }
  const scenario = scenarios.find((candidate) => candidate.key === semanticScenario);
  if (!scenario) return null;
  const variant = scenario.revisions?.[revisionRole];
  if (!variant) {
    throw new Error(`Scenario ${semanticScenario} has no ${revisionRole} definition.`);
  }
  return resolveTemplates(variant.semanticIdNormalization || { scopes: [] }, {});
}

module.exports = {
  comparisonCategory,
  executionRedirectReady,
  EXPECTED_CHANGES,
  GLOBAL_VISUAL_NORMALIZATION_SCHEMA_VERSION,
  SCENARIO_CONTRACT_SCHEMA_VERSION,
  SEMANTIC_SCENARIOS,
  getGlobalVisualNormalizationContract,
  getSemanticIdNormalizationContract,
  getSemanticScenarioCatalog,
  globalExpectedChangeAnnotation,
  resolveSemanticScenarios,
};
