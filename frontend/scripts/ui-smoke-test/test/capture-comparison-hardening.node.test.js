const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const sharp = require('sharp');

const capture = require('../capture-screenshots.js');
const comparison = require('../generate-comparison.js');
const { strictSemanticFixtureManifest, sourceProvenanceFixture } = require('./semantic-fixture.js');
const { semanticIdToken } = require('../semantic-id-normalization.js');

test('artifact ID normalization preserves full and abbreviated presentation and rejects ambiguity', async (t) => {
  const originalDocument = global.document;
  const originalNodeFilter = global.NodeFilter;
  t.after(() => {
    global.document = originalDocument;
    global.NodeFilter = originalNodeFilter;
  });
  const raw = '12345678-1234-1234-1234-123456789abc';
  const semanticId = 'run.training-1/artifact.html[0]';
  const token = semanticIdToken('artifact', semanticId);
  const catalog = [{ kind: 'artifact', value: raw, semanticId, token }];
  const nodes = [
    { nodeValue: raw },
    { nodeValue: '  12345678…9abc  ' },
    { nodeValue: 'Unrelated artifact label' },
  ];
  global.NodeFilter = { SHOW_TEXT: 4 };
  global.document = {
    querySelectorAll: () => [{}],
    createTreeWalker: () => {
      let index = 0;
      return { nextNode: () => nodes[index++] };
    },
  };
  const page = { evaluate: async (runner, arg) => runner(arg) };
  const config = {
    scopes: [{ selector: '#root', kinds: ['artifact'], match: 'exact', minReplacements: 2 }],
  };
  const report = await capture.normalizeSemanticIds(page, config, catalog);
  assert.equal(nodes[0].nodeValue, token);
  assert.equal(nodes[1].nodeValue, `  ${token.slice(0, 8)}…${token.slice(-4)}  `);
  assert.equal(nodes[2].nodeValue, 'Unrelated artifact label');
  assert.equal(report.totalReplacementCount, 2);
  assert.equal(report.scopes[0].entries[0].token, token);
  assert.equal(
    report.scopes[0].entries[0].sourceIdSha256,
    crypto.createHash('sha256').update(raw).digest('hex'),
  );

  nodes[0].nodeValue = '12345678…9abc';
  await assert.rejects(
    capture.normalizeSemanticIds(page, config, [
      ...catalog,
      {
        kind: 'artifact',
        value: '12345678-9999-9999-9999-123456789abc',
        semanticId: 'run.training-1/artifact.markdown[0]',
        token: semanticIdToken('artifact', 'run.training-1/artifact.markdown[0]'),
      },
    ]),
    /Ambiguous shortened artifact ID/,
  );
});

function fixtureDirectory(t) {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ui-smoke-hardening-'));
  t.after(() => fs.rmSync(directory, { force: true, recursive: true }));
  return directory;
}

async function writePng(filePath, width = 10, height = 10, color = '#336699') {
  await sharp({
    create: {
      width,
      height,
      channels: 4,
      background: color,
    },
  })
    .png()
    .toFile(filePath);
}

function captureResult(filename, overrides = {}) {
  const match = /^(.*)-([1-9]\d*)x([1-9]\d*)\.png$/.exec(filename);
  assert.ok(match, `invalid fixture filename: ${filename}`);
  return {
    filename,
    page: match[1],
    required: true,
    status: 'success',
    viewport: { width: Number(match[2]), height: Number(match[3]) },
    ...overrides,
  };
}

function sha256File(filePath) {
  return crypto.createHash('sha256').update(fs.readFileSync(filePath)).digest('hex');
}

function writeCaptureManifest(directory, results, label, overrides = {}) {
  const now = Date.now();
  const startedAt = new Date(now - 2000).toISOString();
  const completedAt = new Date(now + 2000).toISOString();
  const normalizedResults = results.map((result) => {
    if (result.status !== 'success' && result.status !== 'degraded') {
      return result;
    }
    return {
      ...result,
      capturedAt: result.capturedAt || new Date(now).toISOString(),
      semanticIdNormalization: result.semanticIdNormalization || {
        complete: true,
        derivedColorScopes: [],
        schemaVersion: 'ui-smoke-id-normalization/v2',
        scopes: [],
        totalReplacementCount: 0,
      },
      sha256: result.sha256 || sha256File(path.join(directory, result.filename)),
    };
  });
  const requiredIncomplete = normalizedResults.some(
    (result) => result.required && result.status !== 'success',
  );
  const hasCapturedScreenshot = normalizedResults.some(
    (result) => result.status === 'success' || result.status === 'degraded',
  );
  const complete = !requiredIncomplete && hasCapturedScreenshot;
  const directoryName = path.basename(directory);
  const revisionRole =
    overrides.revisionRole ||
    (directoryName === 'main' || directoryName === 'base' ? 'base' : 'head');
  const inputAttestation = (name, value) => {
    const inputPath = path.join(directory, `${name}.json`);
    const contents = `${JSON.stringify(value)}\n`;
    fs.writeFileSync(inputPath, contents);
    return {
      path: inputPath,
      schemaVersion: value.schemaVersion ?? null,
      sha256: crypto.createHash('sha256').update(contents).digest('hex'),
      sizeBytes: Buffer.byteLength(contents),
    };
  };
  fs.writeFileSync(
    path.join(directory, 'manifest.json'),
    `${JSON.stringify(
      {
        schemaVersion: 3,
        captureId: overrides.captureId || `${label}-capture`,
        label,
        browser: overrides.browser || {
          engine: 'chromium',
          playwrightVersion: '1.55.0',
          version: 'test-chromium',
        },
        deterministicRendering: overrides.deterministicRendering || {
          colorScheme: 'light',
          locale: 'en-US',
          semanticIdNormalization: {
            derivedColorPalette: ['#4285f4', '#2b9c1e', '#e00000', '#8026c0', '#9dafff', '#82c57a'],
            failOnReplacementCountMismatch: true,
            mode: 'disabled-browser-compatibility',
            rawIdentifierPolicy: 'SHA-256 attestation only',
            schemaVersion: 'ui-smoke-id-normalization/v2',
            tokenFormat: 'kind-shaped-sha256/v2',
          },
          timezone: 'UTC',
        },
        startedAt,
        completedAt,
        fatalErrors: [],
        inputs: overrides.inputs || {
          revisionRole,
          seedManifest: inputAttestation('seed', {
            schemaVersion: 'ui-smoke-seed/v1',
          }),
          semanticManifest: null,
          sourceProvenance: null,
        },
        scenarioContractSchemaVersion: overrides.scenarioContractSchemaVersion ?? false,
        viewports: [
          ...new Map(
            normalizedResults.map((result) => [
              `${result.viewport.width}x${result.viewport.height}`,
              result.viewport,
            ]),
          ).values(),
        ],
        results: normalizedResults,
        complete,
        summary: { complete },
      },
      null,
      2,
    )}\n`,
  );
}

function comparisonOptions(mainDir, prDir, outputDir, overrides = {}) {
  return {
    diffThreshold: 0,
    failThreshold: null,
    failThresholdRaw: '',
    looksSameClusterSize: 8,
    looksSameTolerance: 2.3,
    mainDir,
    outputDir,
    prDir,
    ...overrides,
  };
}

const equalAnalysis = async () => ({
  equal: true,
  differentPixels: 0,
  totalPixels: 100,
  diffBounds: null,
  diffClusters: [],
});

test('parseViewports accepts only positive integer WIDTHxHEIGHT values', () => {
  assert.deepEqual(capture.parseViewports('1280x800, 390x844'), [
    { width: 1280, height: 800 },
    { width: 390, height: 844 },
  ]);

  for (const invalid of [
    '',
    '0x800',
    '-1x800',
    '1.5x800',
    '1280x0',
    '1e3x800',
    '1X1',
    '1280x800,1280x800',
  ]) {
    assert.throws(() => capture.parseViewports(invalid), /viewport|required/i);
  }
});

test('base URL handling preserves protocol, hostname, port, and path', () => {
  const options = capture.parseCaptureOptions(
    [
      '--base-url',
      'https://example.test:8443/kfp/?tenant=example',
      '--output',
      '/tmp/output',
      '--normalization-mode',
      'disabled-browser-compatibility',
    ],
    {},
  );
  assert.equal(options.baseUrl, 'https://example.test:8443/kfp?tenant=example');
  assert.equal(
    capture.resolveCaptureUrl(options.baseUrl, '/#/pipelines'),
    'https://example.test:8443/kfp/?tenant=example#/pipelines',
  );

  const portFallback = capture.parseCaptureOptions(
    ['--port', '4567', '--normalization-mode', 'disabled-browser-compatibility'],
    {},
  );
  assert.equal(portFallback.baseUrl, 'http://localhost:4567');

  const provenance = capture.parseCaptureOptions(
    [
      '--revision-role',
      'head',
      '--normalization-mode',
      'semantic-full-stack',
      '--semantic-manifest',
      '/tmp/semantic.json',
      '--source-provenance',
      '/tmp/source.json',
    ],
    {},
  );
  assert.equal(provenance.revisionRole, 'head');
  assert.equal(provenance.semanticManifestPath, '/tmp/semantic.json');
  assert.equal(provenance.sourceProvenancePath, '/tmp/source.json');
});

test('direct-tool parsers reject unknown, duplicate, and ambiguous arguments', () => {
  assert.throws(() => capture.parseCaptureOptions(['--unknown', 'value'], {}), /Unknown/);
  assert.throws(
    () => capture.parseCaptureOptions(['--port', '4001', '--port', '4002'], {}),
    /Duplicate/,
  );
  assert.throws(
    () =>
      capture.parseCaptureOptions(['--base-url', 'http://localhost:4001', '--port', '4001'], {}),
    /mutually exclusive/,
  );
  assert.throws(
    () =>
      capture.parseCaptureOptions(
        [
          '--normalization-mode',
          'semantic-full-stack',
          '--semantic-manifest',
          '/tmp/semantic.json',
        ],
        {},
      ),
    /revision-role is required/,
  );
  assert.throws(
    () =>
      capture.parseCaptureOptions(
        ['--normalization-mode', 'disabled-browser-compatibility', '--revision-role', 'other'],
        {},
      ),
    /base, head, or current/,
  );
  assert.throws(() => capture.parseCaptureOptions([], {}), /normalization-mode is required/);
  assert.throws(
    () => comparison.parseComparisonOptions(['--main', 'one', '--main', 'two'], {}),
    /Duplicate/,
  );
  assert.throws(
    () => comparison.parseComparisonOptions(['--not-a-real-option', 'value'], {}),
    /Unknown/,
  );
});

test('comparison refuses aliased input/output directories before deleting captures', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  const capturePath = path.join(mainDir, 'pipelines-10x10.png');
  fs.writeFileSync(capturePath, 'keep-me');

  await assert.rejects(
    comparison.runComparison(comparisonOptions(mainDir, prDir, mainDir)),
    /--main and --output must resolve to distinct directories/,
  );
  assert.equal(fs.readFileSync(capturePath, 'utf8'), 'keep-me');

  const alias = path.join(root, 'main-alias');
  fs.symlinkSync(mainDir, alias);
  await assert.rejects(
    comparison.runComparison(comparisonOptions(mainDir, alias, path.join(root, 'output'))),
    /--main and --pr must resolve to distinct directories/,
  );
});

test('waitForFunction actions invoke the supplied predicate', async () => {
  let invoked = false;
  const page = {
    waitForFunction: async (runner, argument, options) => {
      assert.equal(typeof runner, 'function');
      assert.equal(argument, undefined);
      assert.deepEqual(options, { timeout: 10000 });
      invoked = await runner();
    },
  };

  await capture.executeActions(page, [{ type: 'waitForFunction', predicate: () => 2 + 2 === 4 }]);
  assert.equal(invoked, true);
});

test('waitForSelectedTab accepts ARIA tabs and styled MD2Tabs buttons', async (t) => {
  const originalDocument = global.document;
  const originalGetComputedStyle = global.getComputedStyle;
  t.after(() => {
    global.document = originalDocument;
    global.getComputedStyle = originalGetComputedStyle;
  });

  const candidates = [
    { getAttribute: () => null, textContent: 'Input/Output' },
    { getAttribute: () => 'true', textContent: 'Logs' },
  ];
  global.document = {
    querySelectorAll: (selector) => {
      assert.equal(selector, '[role="tab"], button');
      return candidates;
    },
  };
  global.getComputedStyle = (candidate) => ({
    fontWeight: candidate === candidates[0] ? '700' : '400',
  });

  const observed = [];
  const page = {
    locator: () => ({ first: () => ({}) }),
    waitForFunction: async (runner, argument, options) => {
      observed.push(runner(argument));
      assert.deepEqual(options, { timeout: 10000 });
    },
  };

  await capture.executeActions(page, [
    {
      type: 'waitForSelectedTab',
      selector: '[role="tab"], button',
      text: 'Input/Output',
    },
    { type: 'waitForSelectedTab', selector: '[role="tab"], button', text: 'Logs' },
  ]);
  assert.deepEqual(observed, [true, true]);
});

test('capture scroll normalization resets and verifies the document viewport', async () => {
  const calls = [];
  let x = 17;
  let y = 29;
  const page = {
    evaluate: async (runner) => {
      const source = String(runner);
      if (source.includes('window.scrollTo')) {
        calls.push('reset');
        x = 0;
        y = 0;
        return undefined;
      }
      calls.push('read');
      return { x, y };
    },
    waitForFunction: async (runner, argument, options) => {
      calls.push('assert');
      assert.equal(argument, undefined);
      assert.deepEqual(options, { timeout: 10000 });
      assert.match(String(runner), /scrollingElement\.scrollTop === 0/);
    },
  };

  assert.deepEqual(await capture.normalizeDocumentScroll(page), { x: 0, y: 0 });
  assert.deepEqual(calls, ['reset', 'assert', 'read']);
});

test('capture resets nested overflow containers even when the document never scrolled', async (t) => {
  const originalDocument = global.document;
  const originalWindow = global.window;
  t.after(() => {
    global.document = originalDocument;
    global.window = originalWindow;
  });
  const nested = [
    { scrollTop: 430, scrollLeft: 0 },
    { scrollTop: 82, scrollLeft: 12 },
  ];
  global.document = {
    scrollingElement: { scrollTop: 0, scrollLeft: 0 },
    querySelectorAll: () => nested,
  };
  global.window = { scrollX: 0, scrollY: 0, scrollTo() {} };
  const page = {
    evaluate: async (runner) => runner(),
    waitForFunction: async (runner) => assert.equal(runner(), true),
  };
  assert.deepEqual(await capture.normalizeDocumentScroll(page), { x: 0, y: 0 });
  assert.deepEqual(nested, [
    { scrollTop: 0, scrollLeft: 0 },
    { scrollTop: 0, scrollLeft: 0 },
  ]);
});

test('capture preserves auto-follow logs and AutoSizer sensors while resetting app scrolling', async (t) => {
  const originalDocument = global.document;
  const originalWindow = global.window;
  t.after(() => {
    global.document = originalDocument;
    global.window = originalWindow;
  });
  const app = { scrollTop: 82, scrollLeft: 12 };
  const logs = {
    get scrollTop() {
      return 430;
    },
    set scrollTop(value) {
      assert.fail('must not fight log auto-follow');
    },
    scrollLeft: 0,
  };
  global.document = {
    scrollingElement: { scrollTop: 0, scrollLeft: 0 },
    querySelectorAll: (selector) => {
      const elements = [app];
      if (!selector.includes('#logViewer *')) elements.push(logs);
      if (!selector.includes('.resize-triggers *')) {
        elements.push({ scrollTop: 1, scrollLeft: 1 });
      }
      return elements;
    },
  };
  global.window = { scrollX: 0, scrollY: 0, scrollTo() {} };
  const page = {
    evaluate: async (runner) => runner(),
    waitForFunction: async (runner) => assert.equal(runner(), true),
  };
  assert.deepEqual(await capture.normalizeDocumentScroll(page), { x: 0, y: 0 });
  assert.deepEqual(app, { scrollTop: 0, scrollLeft: 0 });
  assert.equal(logs.scrollTop, 430);
});

test('capture clears pointer hover before settling and resetting the viewport', async () => {
  const events = [];
  const page = {
    mouse: { move: async (x, y) => events.push(['pointer', x, y]) },
    waitForTimeout: async (ms) => events.push(['settle', ms]),
    frames: () => [],
    evaluate: async (runner) => {
      events.push(['scroll']);
      return { x: 0, y: 0 };
    },
    waitForFunction: async () => {},
  };
  await capture.prepareCaptureViewport(page);
  assert.deepEqual(events.slice(0, 3), [['pointer', -1, -1], ['settle', 350], ['scroll']]);
});

test('scenario target scrolling occurs after all viewport resets', async () => {
  const events = [];
  const page = {
    mouse: { move: async () => {} },
    waitForTimeout: async () => {},
    frames: () => [],
    evaluate: async () => {
      events.push('evaluate');
      return { x: 0, y: 0 };
    },
    waitForFunction: async () => {
      events.push('reset-assertion');
    },
    locator: (selector) => {
      assert.equal(selector, 'table');
      return {
        first: () => ({ scrollIntoViewIfNeeded: async () => events.push('target-scroll') }),
      };
    },
  };
  await capture.prepareCaptureViewport(page, { selector: 'table', scrollIntoView: true });
  assert.ok(events.indexOf('target-scroll') > events.indexOf('reset-assertion'));
  assert.deepEqual(events.slice(-2), ['target-scroll', 'evaluate']);
});

test('fixture list sorting uses the application control and waits for its response', async () => {
  let ascending = false;
  let clicks = 0;
  let waits = 0;
  const page = {
    locator: () => ({
      filter: () => ({
        evaluate: async (predicate) =>
          predicate({
            classList: {
              contains: (key) =>
                key === 'Mui-active' || (ascending && key === 'MuiTableSortLabel-directionAsc'),
            },
            querySelector: () => null,
          }),
        click: async () => {
          clicks += 1;
          ascending = true;
        },
      }),
    }),
    waitForLoadState: async () => {
      waits += 1;
    },
  };
  await capture.sortFixtureList(page, 'Pipeline name');
  assert.equal(clicks, 1);
  assert.equal(waits, 1);
  await capture.sortFixtureList(page, 'Pipeline name');
  assert.equal(clicks, 1);
});

test('timestamp normalization accepts Intl nonbreaking spaces without masking fixture labels', async (t) => {
  const originalDocument = global.document;
  const originalNodeFilter = global.NodeFilter;
  t.after(() => {
    global.document = originalDocument;
    global.NodeFilter = originalNodeFilter;
  });
  const row = {
    parentElement: {
      parentElement: {
        previousElementSibling: {
          children: [{ title: 'Description' }, { title: 'Start time' }, { title: 'Uploaded on' }],
        },
      },
    },
  };
  row.children = [0, 1, 2].map(() => ({
    parentElement: row,
    closest: (selector) => (selector === '[data-testid="table-row"]' ? row : null),
  }));
  const nodes = [
    {
      nodeValue: '9/5/2026, 11:01:00\u202fAM',
      parentElement: { previousElementSibling: { textContent: 'Created at' } },
    },
    { nodeValue: 'UI Smoke Training Run 1 — accuracy 0.95' },
    {
      nodeValue: 'Sat Sep 05 2026 11:01:00 GMT+0000 (Coordinated Universal Time)',
      parentElement: { previousElementSibling: { textContent: 'Start time' } },
    },
    { nodeValue: '2026-09-05T11:01:00Z duration 00:01:22' },
    {
      nodeValue: '00:02:33',
      parentElement: { previousElementSibling: { textContent: 'Duration' } },
    },
    ...row.children.map((parentElement) => ({ nodeValue: '2026-09-05T11:01:00Z', parentElement })),
  ];
  let index = 0;
  global.NodeFilter = { SHOW_TEXT: 4 };
  global.document = {
    body: {},
    createTreeWalker: () => ({ nextNode: () => nodes[index++] }),
  };
  await capture.normalizeDynamicText({ evaluate: async (runner, arg) => runner(arg) });
  assert.equal(nodes[0].nodeValue, '1/2/2030, 3:04:05 AM');
  assert.equal(nodes[1].nodeValue, 'UI Smoke Training Run 1 — accuracy 0.95');
  assert.equal(nodes[2].nodeValue, new Date('2030-01-02T03:04:05.000Z').toString());
  assert.equal(nodes[3].nodeValue, '2026-09-05T11:01:00Z duration 00:01:22');
  assert.equal(nodes[4].nodeValue, '00:00:42');
  assert.equal(nodes[5].nodeValue, '2026-09-05T11:01:00Z');
  assert.equal(nodes[6].nodeValue, '2030-01-02T03:04:05.000Z');
  assert.equal(nodes[7].nodeValue, '2030-01-02T03:04:05.000Z');
});

test('timestamp normalization preserves split semantic time layout without masking artifact names', async (t) => {
  const saved = { document: global.document, NodeFilter: global.NodeFilter };
  t.after(() => Object.assign(global, saved));
  const timestampParent = (timestamp) => ({
    closest: (selector) =>
      selector === 'time[datetime]' ? { getAttribute: () => timestamp } : null,
  });
  const nodes = [
    { nodeValue: '9/6/2026', parentElement: timestampParent('2026-09-06T23:00:00Z') },
    { nodeValue: '11:00:00\u202fPM', parentElement: timestampParent('2026-09-06T23:00:00Z') },
    { nodeValue: '9/6/2026', parentElement: timestampParent(null) },
    { nodeValue: '9/6/2026', parentElement: timestampParent('invalid') },
    { nodeValue: 'accuracy 0.92', parentElement: timestampParent('2026-09-06T23:00:00Z') },
  ];
  let index = 0;
  global.NodeFilter = { SHOW_TEXT: 4 };
  global.document = { body: {}, createTreeWalker: () => ({ nextNode: () => nodes[index++] }) };
  await capture.normalizeDynamicText({ evaluate: async (runner, arg) => runner(arg) });
  assert.deepEqual(
    nodes.map(({ nodeValue }) => nodeValue),
    ['1/2/2030', '3:04:05 AM', '9/6/2026', '9/6/2026', 'accuracy 0.92'],
  );
});

test('scenario viewport sizing preserves wider/taller requests and records actual dimensions', () => {
  const scenario = { minimumCaptureHeight: 1200 };
  const runtimeViewer = { minimumCaptureWidth: 2200, minimumCaptureHeight: 1200 };
  assert.deepEqual(
    capture.captureViewports(runtimeViewer, [
      { width: 1280, height: 800 },
      { width: 1280, height: 1000 },
    ]),
    [
      { width: 1280, height: 800 },
      { width: 2200, height: 1200 },
      { width: 1280, height: 1000 },
    ],
  );
  assert.deepEqual(capture.captureViewports(runtimeViewer, [{ width: 2400, height: 1600 }]), [
    { width: 2400, height: 1600 },
  ]);
  assert.deepEqual(capture.captureViewports({}, [{ width: 1280, height: 800 }]), [
    { width: 1280, height: 800 },
  ]);
  assert.deepEqual(capture.captureViewport(runtimeViewer, { width: 1280, height: 800 }), {
    width: 2200,
    height: 1200,
  });
  assert.deepEqual(capture.captureViewport(runtimeViewer, { width: 2400, height: 1600 }), {
    width: 2400,
    height: 1600,
  });
  assert.deepEqual(capture.captureViewport(scenario, { width: 1280, height: 800 }), {
    width: 1280,
    height: 1200,
  });
  assert.deepEqual(capture.captureViewport(scenario, { width: 1920, height: 1400 }), {
    width: 1920,
    height: 1400,
  });
  assert.deepEqual(capture.captureViewport({}, { width: 1280, height: 800 }), {
    width: 1280,
    height: 800,
  });
});

test('viewer framing rejects missing, clipped, and overflow-hidden content', async (t) => {
  const saved = {
    document: global.document,
    window: global.window,
    getComputedStyle: global.getComputedStyle,
  };
  t.after(() => Object.assign(global, saved));
  global.window = { innerWidth: 1280, innerHeight: 1200 };
  let bottom = 900;
  let parentBottom = 1100;
  let count = 2;
  global.getComputedStyle = () => ({ overflowY: 'auto', overflowX: 'visible' });
  const element = {
    getBoundingClientRect: () => ({
      width: 400,
      height: 600,
      top: 300,
      left: 230,
      right: 630,
      bottom,
    }),
    parentElement: {
      getBoundingClientRect: () => ({ top: 100, bottom: parentBottom }),
      parentElement: null,
    },
  };
  global.document = { querySelectorAll: () => Array(count).fill(element) };
  const results = [];
  const page = { waitForFunction: async (predicate, arg) => results.push(predicate(arg)) };
  const region = { selector: 'iframe', minCount: 2 };
  await capture.assertCaptureRegion(page, region);
  bottom = 1300;
  await capture.assertCaptureRegion(page, region);
  await capture.assertCaptureRegion(page, region, false);
  bottom = 900;
  parentBottom = 800;
  await capture.assertCaptureRegion(page, region);
  await capture.assertCaptureRegion(page, region, false);
  parentBottom = 1100;
  count = 1;
  await capture.assertCaptureRegion(page, region);
  await capture.assertCaptureRegion(page, region, false);
  assert.deepEqual(results, [true, false, true, false, true, false, false]);
});

test('matrix framing also rejects a cell overflowing an otherwise visible table', async (t) => {
  const saved = {
    document: global.document,
    window: global.window,
    getComputedStyle: global.getComputedStyle,
  };
  t.after(() => Object.assign(global, saved));
  global.window = { innerWidth: 1280, innerHeight: 800 };
  global.getComputedStyle = () => ({ overflowY: 'visible', overflowX: 'visible' });
  let cellRight = 600;
  const cell = {
    parentElement: null,
    getBoundingClientRect: () => ({
      width: 100,
      height: 100,
      top: 200,
      left: 500,
      right: cellRight,
      bottom: 300,
    }),
  };
  const table = {
    parentElement: null,
    querySelectorAll: () => [cell],
    getBoundingClientRect: () => ({
      width: 400,
      height: 400,
      top: 100,
      left: 300,
      right: 700,
      bottom: 500,
    }),
  };
  global.document = { querySelectorAll: () => [table] };
  const results = [];
  const page = { waitForFunction: async (predicate, args) => results.push(predicate(args)) };
  const region = { selector: 'table', minCount: 1, includeDescendants: 'td, th' };
  await capture.assertCaptureRegion(page, region);
  cellRight = 1400;
  await capture.assertCaptureRegion(page, region);
  assert.deepEqual(results, [true, false]);
});

test('ROC framing rejects the clipped last legend label at ordinary and expanded viewports', async (t) => {
  const saved = {
    document: global.document,
    window: global.window,
    getComputedStyle: global.getComputedStyle,
  };
  t.after(() => Object.assign(global, saved));
  global.window = { innerWidth: 1280, innerHeight: 800 };
  global.getComputedStyle = () => ({ overflowY: 'visible', overflowX: 'visible' });
  let labelBottom = 790;
  const item = (bottom) => ({
    parentElement: null,
    querySelectorAll: () => [],
    getBoundingClientRect: () => ({
      width: 200,
      height: 40,
      top: 700,
      left: 300,
      right: 500,
      bottom,
    }),
  });
  const label = {
    ...item(790),
    getBoundingClientRect: () => ({
      width: 200,
      height: 40,
      top: 750,
      left: 300,
      right: 500,
      bottom: labelBottom,
    }),
  };
  const lastEntry = { ...item(790), querySelectorAll: () => [label] };
  global.document = { querySelectorAll: () => [item(600), item(780), item(780), lastEntry] };
  const results = [];
  const page = { waitForFunction: async (predicate, args) => results.push(predicate(args)) };
  const region = {
    selector: 'plot, legend-entry',
    minCount: 4,
    includeDescendants: 'span',
    alwaysRequireFullVisibility: true,
  };
  await capture.assertCaptureRegion(page, region, false);
  labelBottom = 810;
  await capture.assertCaptureRegion(page, region, false);
  global.window.innerHeight = 1200;
  await capture.assertCaptureRegion(page, region, true);
  labelBottom = 1210;
  await capture.assertCaptureRegion(page, region, true);
  assert.deepEqual(results, [true, false, true, false]);
});

test('volatile metadata normalization is scoped to sidebar version and log prefixes', async (t) => {
  const saved = { document: global.document, NodeFilter: global.NodeFilter };
  t.after(() => Object.assign(global, saved));
  const nodes = [
    {
      nodeValue: 'be4723e337',
      parentElement: { closest: () => ({ previousElementSibling: { textContent: 'Version: ' } }) },
    },
    {
      nodeValue: 'I0906 18:22:33.123456 21 main.go:139] retry completed',
      parentElement: { closest: (selector) => (selector === '#logViewer' ? {} : null) },
    },
    {
      nodeValue: 'I0906 18:22:33.123456 21 main.go:139] report example',
      parentElement: { closest: () => null },
    },
  ];
  let index = 0;
  global.NodeFilter = { SHOW_TEXT: 4 };
  global.document = { body: {}, createTreeWalker: () => ({ nextNode: () => nodes[index++] }) };
  await capture.normalizeDynamicText({ evaluate: async (predicate, arg) => predicate(arg) });
  assert.equal(nodes[0].nodeValue, '[build version]');
  assert.equal(nodes[1].nodeValue, 'I0102 03:04:05.000000 1 main.go:0] retry completed');
  assert.equal(nodes[2].nodeValue, 'I0906 18:22:33.123456 21 main.go:139] report example');
});

test('comparison fails closed when paired document scroll positions differ', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputDir = path.join(root, 'comparison');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  const filename = 'pipelines-10x10.png';
  await Promise.all([writePng(path.join(mainDir, filename)), writePng(path.join(prDir, filename))]);
  writeCaptureManifest(
    mainDir,
    [captureResult(filename, { documentScroll: { x: 0, y: 0 } })],
    'base',
  );
  writeCaptureManifest(
    prDir,
    [captureResult(filename, { documentScroll: { x: 0, y: 40 } })],
    'head',
  );

  const result = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir));
  assert.equal(result.exitCode, 1);
  assert.equal(result.summary.stats.failed, 1);
  assert.match(result.summary.results[0].error, /document scroll position differs/);
  assert.equal(result.summary.results[0].thresholdsEvaluated, false);
});

test('compare capture readiness rejects loaders and error states', (t) => {
  const originalDocument = global.document;
  t.after(() => {
    global.document = originalDocument;
  });

  const installDocument = ({ error = false, loading = false, rows = 2 } = {}) => {
    global.document = {
      body: { innerText: 'Run Comparison Parameters Scalar Metrics' },
      querySelector(selector) {
        return selector === '[role="alert"]' && error ? {} : null;
      },
      querySelectorAll(selector) {
        if (selector.includes('circularprogress')) return { length: loading ? 1 : 0 };
        if (selector === '[data-testid="table-row"]') return { length: rows };
        return { length: 0 };
      },
    };
  };

  installDocument();
  assert.equal(capture.comparePageReadyPredicate(), true);
  installDocument({ loading: true });
  assert.equal(capture.comparePageReadyPredicate(), false);
  installDocument({ error: true });
  assert.equal(capture.comparePageReadyPredicate(), false);
  installDocument({ rows: 0 });
  assert.equal(capture.comparePageReadyPredicate(), false);
});

test('seeded scalar-metrics readiness requires deterministic populated metrics', (t) => {
  const originalDocument = global.document;
  t.after(() => {
    global.document = originalDocument;
  });

  const installDocument = ({ empty = false, labels = [] } = {}) => {
    global.document = {
      body: {
        innerText: empty
          ? 'There are no Scalar Metrics artifacts available on the selected runs.'
          : 'Run Comparison Scalar Metrics',
      },
      querySelectorAll(selector) {
        if (selector === 'table tbody tr > td:first-child[title]') {
          return labels.map((label) => ({ getAttribute: () => label }));
        }
        return [];
      },
    };
  };

  installDocument({ empty: true, labels: ['accuracy', 'loss'] });
  assert.equal(capture.scalarMetricsReadyPredicate(), false);
  installDocument({ labels: ['accuracy'] });
  assert.equal(capture.scalarMetricsReadyPredicate(), false);
  installDocument({ labels: ['accuracy', 'loss'] });
  assert.equal(capture.scalarMetricsReadyPredicate(), true);
});

test('seeded ROC readiness requires a non-empty heading and rendered data line', (t) => {
  const originalDocument = global.document;
  t.after(() => {
    global.document = originalDocument;
  });

  const installDocument = ({ empty = false, heading = null, line = false } = {}) => {
    global.document = {
      body: {
        innerText: empty
          ? 'There are no ROC Curve artifacts available on the selected runs.'
          : 'ROC Curve',
      },
      querySelector(selector) {
        return selector === '.recharts-wrapper .recharts-line-curve' && line ? {} : null;
      },
      querySelectorAll(selector) {
        return selector === 'h3' && heading ? [{ textContent: heading }] : [];
      },
    };
  };

  installDocument({ empty: true, heading: 'ROC Curve: metrics', line: true });
  assert.equal(capture.rocCurveReadyPredicate(), false);
  installDocument({ heading: 'ROC Curve: metrics' });
  assert.equal(capture.rocCurveReadyPredicate(), false);
  installDocument({ heading: 'ROC Curve: no artifacts', line: true });
  assert.equal(capture.rocCurveReadyPredicate(), false);
  installDocument({ heading: 'ROC Curve: multiple artifacts', line: true });
  assert.equal(capture.rocCurveReadyPredicate(), true);
});

test('capture cleanup removes only files listed in its ownership marker', (t) => {
  const directory = fixtureDirectory(t);
  for (const filename of [
    'pipelines-1280x800.png',
    'pipelines-390x844.png',
    'other-1280x800.png',
    'notes.png',
    'manifest.json',
  ]) {
    fs.writeFileSync(path.join(directory, filename), filename);
  }
  fs.writeFileSync(
    path.join(directory, capture.CAPTURE_OWNER_FILENAME),
    JSON.stringify({
      schemaVersion: 1,
      files: ['pipelines-1280x800.png', 'pipelines-390x844.png'],
    }),
  );

  capture.cleanCaptureOutputs(directory, ['pipelines-1440x900.png']);
  assert.deepEqual(fs.readdirSync(directory).sort(), [
    capture.CAPTURE_OWNER_FILENAME,
    'notes.png',
    'other-1280x800.png',
  ]);
  assert.deepEqual(
    JSON.parse(fs.readFileSync(path.join(directory, capture.CAPTURE_OWNER_FILENAME), 'utf8')),
    { schemaVersion: 1, files: ['pipelines-1440x900.png'] },
  );
});

test('cleanup validates every output before removing the first one', (t) => {
  const dir = fixtureDirectory(t);
  const image = 'runs-1280x800.png';
  capture.cleanCaptureOutputs(dir, [image]);
  fs.writeFileSync(path.join(dir, image), 'retained');
  fs.mkdirSync(path.join(dir, 'manifest.json'));
  assert.throws(() => capture.cleanCaptureOutputs(dir, [image]), /not a file/);
  assert.equal(fs.readFileSync(path.join(dir, image), 'utf8'), 'retained');
});

test('capture cleanup rejects non-empty unowned and malformed managed directories', (t) => {
  const unowned = fixtureDirectory(t);
  fs.writeFileSync(path.join(unowned, 'pipelines-1280x800.png'), 'keep-me');

  assert.throws(
    () => capture.cleanCaptureOutputs(unowned, ['pipelines-1440x900.png']),
    /non-empty unowned capture directory/,
  );
  assert.equal(fs.readFileSync(path.join(unowned, 'pipelines-1280x800.png'), 'utf8'), 'keep-me');

  const malformed = fixtureDirectory(t);
  fs.writeFileSync(
    path.join(malformed, capture.CAPTURE_OWNER_FILENAME),
    JSON.stringify({ schemaVersion: 1, files: ['../notes.png'] }),
  );
  assert.throws(
    () => capture.cleanCaptureOutputs(malformed, ['pipelines-1440x900.png']),
    /invalid or duplicate filename/,
  );

  const collision = fixtureDirectory(t);
  fs.writeFileSync(
    path.join(collision, capture.CAPTURE_OWNER_FILENAME),
    JSON.stringify({ schemaVersion: 1, files: [] }),
  );
  fs.writeFileSync(path.join(collision, 'pipelines-1440x900.png'), 'keep-me');
  assert.throws(
    () => capture.cleanCaptureOutputs(collision, ['pipelines-1440x900.png']),
    /Refusing to overwrite an unmanaged capture output/,
  );
});

test('required incomplete captures fail while optional skips do not', () => {
  const complete = capture.summarizeCaptureResults([
    { required: true, status: 'success' },
    { required: false, status: 'skipped' },
  ]);
  assert.equal(complete.complete, true);
  assert.equal(complete.requiredIncomplete, 0);

  for (const status of ['skipped', 'degraded', 'failed']) {
    const summary = capture.summarizeCaptureResults([
      { required: true, status },
      { required: false, status: 'success' },
    ]);
    assert.equal(summary.complete, false, `required ${status} should fail`);
    assert.equal(summary.requiredIncomplete, 1);
  }
});

test('pipeline capture uses the current route and page-specific readiness', () => {
  const pipelinePage = capture.PAGES.find((page) => page.name === 'pipeline-create');
  assert.equal(pipelinePage.path, '/#/pipeline_versions/new');
  assert.equal(pipelinePage.waitFor, '#dropZone');
});

test('pipeline details use revision-stable graph and semantic node selectors', (t) => {
  const originalDocument = global.document;
  const originalGetComputedStyle = global.getComputedStyle;
  t.after(() => {
    global.document = originalDocument;
    global.getComputedStyle = originalGetComputedStyle;
  });
  for (const pageName of ['pipeline-details-seeded', 'pipeline-details-seeded-sidepanel']) {
    const page = capture.PAGES.find((candidate) => candidate.name === pageName);
    assert.equal(page.waitFor, capture.PIPELINE_DETAILS_ROOT_SELECTOR);
    assert.equal(page.waitForData, undefined);
    assert.equal(
      page.actions.some(
        (action) =>
          action.type === 'waitForFunction' &&
          action.predicate === capture.pipelineDetailsGraphReadyPredicate,
      ),
      true,
    );
  }
  const sidePanel = capture.PAGES.find(
    (candidate) => candidate.name === 'pipeline-details-seeded-sidepanel',
  );
  assert.equal(
    sidePanel.actions.find((action) => action.type === 'click').selector,
    capture.PIPELINE_DETAILS_WRITE_METRICS_SELECTOR,
  );
  assert.match(capture.PIPELINE_DETAILS_GRAPH_SELECTOR, /pipeline-detail-v1/);
  assert.match(capture.PIPELINE_DETAILS_GRAPH_SELECTOR, /pipeline-detail-v2/);

  const node = {};
  const root = { querySelectorAll: () => [node] };
  global.document = {
    querySelector: (selector) => (selector === '[role="alert"]' ? null : root),
  };
  global.getComputedStyle = () => ({ display: 'block', visibility: 'visible' });
  assert.equal(capture.pipelineDetailsGraphReadyPredicate(), true);
  global.getComputedStyle = () => ({ display: 'none', visibility: 'visible' });
  assert.equal(capture.pipelineDetailsGraphReadyPredicate(), false);
  root.querySelectorAll = () => [];
  assert.equal(capture.pipelineDetailsGraphReadyPredicate(), false);
  global.document.querySelector = (selector) =>
    selector === '[role="alert"]' ? { textContent: 'failed' } : root;
  assert.equal(capture.pipelineDetailsGraphReadyPredicate(), false);
});

test('semantic full-stack capture precisely normalizes the removed Executions nav row', async () => {
  let baseCss = null;
  const basePage = {
    addStyleTag: async ({ content }) => {
      baseCss = content;
    },
    locator: (selector) => {
      assert.equal(selector, '#executionsBtn');
      return {
        count: async () => 1,
        evaluateAll: async () => (baseCss?.includes('display: none !important') ? 1 : 0),
      };
    },
  };
  const baseEvidence = await capture.applyGlobalVisualNormalizations(
    basePage,
    'semantic-full-stack',
    'base',
  );
  assert.equal(baseEvidence.complete, true);
  assert.deepEqual(baseEvidence.rules[0], {
    actualMatches: 1,
    applied: true,
    expectedChange:
      'The Executions sidebar entry is intentionally removed; semantic full-stack base captures hide only that entry so the remaining navigation stays visually comparable.',
    expectedMatches: 1,
    hiddenMatches: 1,
    key: 'executions-navigation-removal',
    operation: 'hide',
    selector: '#executionsBtn',
  });
  assert.equal(baseCss, '#executionsBtn { display: none !important; }');

  let headStyleCalls = 0;
  const headEvidence = await capture.applyGlobalVisualNormalizations(
    {
      addStyleTag: async () => {
        headStyleCalls += 1;
      },
      locator: () => ({ count: async () => 0 }),
    },
    'semantic-full-stack',
    'head',
  );
  assert.equal(headEvidence.complete, true);
  assert.equal(headEvidence.rules[0].applied, false);
  assert.equal(headStyleCalls, 0);
  assert.equal(
    await capture.applyGlobalVisualNormalizations(
      basePage,
      'disabled-browser-compatibility',
      'base',
    ),
    null,
  );

  for (const [role, count] of [
    ['base', 0],
    ['head', 1],
  ]) {
    await assert.rejects(
      capture.applyGlobalVisualNormalizations(
        { locator: () => ({ count: async () => count }) },
        'semantic-full-stack',
        role,
      ),
      (error) => {
        assert.equal(error.captureValidity, 'selector_drift');
        assert.equal(error.globalVisualNormalization.complete, false);
        assert.equal(error.globalVisualNormalization.rules[0].actualMatches, count);
        return true;
      },
    );
  }
});

test('list-page readiness accepts exact empty states without accepting loading or errors', (t) => {
  const originalDocument = global.document;
  t.after(() => {
    global.document = originalDocument;
  });
  const emptyStates = new Map([
    ['pipelines', 'No pipelines found. Click "Upload pipeline" to start.'],
    ['experiments', 'No experiments found. Click "Create experiment" to start.'],
    ['runs', 'No available runs found.'],
    ['recurring-runs', 'No available recurring runs found.'],
    ['executions', 'No executions found.'],
  ]);

  for (const [pageName, emptyState] of emptyStates) {
    const page = capture.PAGES.find((candidate) => candidate.name === pageName);
    const { predicate, argument } = page.actions.find(
      (action) => action.type === 'waitForFunction',
    );
    global.document = {
      body: { innerText: emptyState },
      querySelector: () => null,
      querySelectorAll: () => [],
    };
    assert.equal(predicate(argument), true, `${pageName} should accept its exact empty state`);
    global.document.body.innerText = 'Loading...';
    assert.equal(predicate(argument), false, `${pageName} should not accept loading text`);
    global.document.body.innerText = `Error: ${emptyState}`;
    global.document.querySelector = () => ({ role: 'alert' });
    assert.equal(
      predicate(argument),
      false,
      `${pageName} should reject an error alongside empty text`,
    );
  }
});

test('ordinary executions accepts the native redirect only when Runs is ready', (t) => {
  const { document, location } = global;
  t.after(() => {
    global.document = document;
    global.location = location;
  });
  const action = capture.PAGES.find((page) => page.name === 'executions').actions[0];
  global.location = { hash: '#/runs?from=executions' };
  const notice = {
    matches: () => true,
    textContent: 'Execution pages have moved to Runs and task details.',
  };
  const rows = [];
  global.document = {
    querySelectorAll: (selector) =>
      selector === '[role="alert"]' ? [notice] : selector.includes('table-row') ? rows : [],
  };
  global.document.body = { innerText: '' };
  assert.equal(action.predicate(action.argument), false);
  global.document.body.innerText = 'No available runs found.';
  assert.equal(action.predicate(action.argument), true);
  assert.equal(action.predicate(false), false);
  global.document.body.innerText = '';
  rows.push({});
  assert.equal(action.predicate(action.argument), true);
  notice.textContent = 'Unexpected error';
  assert.equal(action.predicate(action.argument), false);
});

test('comparison reports require the expected label in each panel', async () => {
  for (const selector of ['iframe', '.markdown-viewer']) {
    const runLabels = ['first', 'second'];
    for (const labels of [runLabels, ['second', 'first'], ['first', 'first']]) {
      const panel = (index) => ({
        getByText: (label, options) => ({
          waitFor: async () => {
            assert.ok(options.exact);
            if (labels[index] !== label) throw new Error('wrong report');
          },
        }),
      });
      const page = {
        locator: () => ({
          first: () => null,
          nth: (index) =>
            selector === 'iframe' ? { contentFrame: () => panel(index) } : panel(index),
        }),
      };
      const result = capture.executeActions(page, [
        { type: 'waitForComparisonReports', selector, runLabels },
      ]);
      if (labels === runLabels) await result;
      else await assert.rejects(result, /wrong report/);
    }
  }
});

test('navigation validation rejects missing and unsuccessful HTTP responses', () => {
  assert.throws(
    () => capture.assertNavigationResponse(null, 'http://example.test'),
    /did not return/,
  );
  assert.throws(
    () =>
      capture.assertNavigationResponse(
        { ok: () => false, status: () => 500, statusText: () => 'Internal Server Error' },
        'http://example.test',
      ),
    /HTTP 500 Internal Server Error/,
  );
  assert.doesNotThrow(() =>
    capture.assertNavigationResponse(
      { ok: () => true, status: () => 200, statusText: () => 'OK' },
      'http://example.test',
    ),
  );
});

test('capture network isolation blocks another loopback port and cross-origin WebSockets', async () => {
  let httpHandler;
  let webSocketHandler;
  await capture.installNetworkIsolation(
    {
      route: async (_pattern, handler) => {
        httpHandler = handler;
      },
      routeWebSocket: async (_pattern, handler) => {
        webSocketHandler = handler;
      },
    },
    'http://127.0.0.1:4002/kfp',
  );

  const decisionFor = async (url, locations = []) => {
    let decision;
    await httpHandler({
      abort: async () => {
        decision = 'abort';
      },
      fetch: async ({ url: target, maxRedirects }) => {
        assert.equal(maxRedirects, 0);
        assert.equal(new URL(target).origin, 'http://127.0.0.1:4002');
        const location = locations.shift();
        return {
          headers: () => ({ location }),
          status: () => (location ? 302 : 200),
          dispose: async () => {},
        };
      },
      fulfill: async () => {
        decision = 'continue';
      },
      request: () => ({ url: () => url, method: () => 'GET' }),
    });
    return decision;
  };
  assert.equal(await decisionFor('http://127.0.0.1:4002/apis/v2beta1/runs'), 'continue');
  assert.equal(await decisionFor('http://127.0.0.1:3001/apis/v2beta1/runs'), 'abort');
  assert.equal(await decisionFor('https://example.com/tracker'), 'abort');
  assert.equal(
    await decisionFor('http://127.0.0.1:4002/start', ['/next', '//localhost:4002/other']),
    'abort',
  );
  assert.equal(await decisionFor('http://127.0.0.1:4002/start', ['/next']), 'continue');

  let connected = false;
  webSocketHandler({
    connectToServer: () => {
      connected = true;
    },
    url: () => 'ws://127.0.0.1:3001/private',
  });
  assert.equal(connected, false);
  webSocketHandler({
    connectToServer: () => {
      connected = true;
    },
    url: () => 'ws://127.0.0.1:4002/events',
  });
  assert.equal(connected, true);
});

test('capture flow uses browser sandbox defaults, stabilizes rendering, and enforces navigation', async (t) => {
  const root = fixtureDirectory(t);
  const makeChromium = (status, events) => ({
    launch: async (launchOptions) => {
      assert.deepEqual(launchOptions, { headless: true });
      return {
        newContext: async ({ viewport: inheritedViewport }) => ({
          route: async () => events.push('network-route'),
          routeWebSocket: async () => events.push('websocket-route'),
          newPage: async () => {
            events.push('new-page');
            let navigationCount = 0;
            let actualViewport = inheritedViewport;
            return {
              mouse: { move: async () => events.push('neutral-pointer') },
              frames: () => [],
              setViewportSize: async ({ width, height }) => {
                actualViewport = { width, height };
                events.push(`viewport:${width}x${height}`);
              },
              emulateMedia: async () => events.push('reduced-motion'),
              addInitScript: async () => events.push('init-css'),
              goto: async (url) => {
                events.push(`goto:${url}`);
                navigationCount += 1;
                if (navigationCount > 1) {
                  return null;
                }
                return {
                  ok: () => status >= 200 && status < 300,
                  status: () => status,
                  statusText: () => (status === 200 ? 'OK' : 'Server Error'),
                };
              },
              evaluate: async (pageFunction) => {
                const source = String(pageFunction);
                if (source.includes('querySelectorAll(scope.selector)')) {
                  events.push('semantic-id-normalization');
                  return [{ counts: { 'run.training-1': 1 }, rootCount: 1 }];
                }
                events.push(source.includes('document.fonts') ? 'fonts' : 'css');
              },
              locator: () => ({
                count: async () => 0,
                first: () => ({ click: async () => events.push('click') }),
                filter: () => ({ evaluate: async () => true }),
              }),
              waitForFunction: async () => events.push('action'),
              waitForSelector: async () => events.push('selector'),
              waitForTimeout: async () => events.push('settled'),
              screenshot: async (screenshotOptions) => {
                assert.equal(screenshotOptions.animations, 'disabled');
                assert.equal(screenshotOptions.path, undefined);
                events.push('screenshot');
                return Buffer.from('synthetic screenshot');
              },
              close: async () => events.push('page-close'),
            };
          },
          close: async () => events.push('context-close'),
        }),
        close: async () => events.push('browser-close'),
      };
    },
  });
  const seedManifestPath = path.join(root, 'seed.json');
  const semanticManifestPath = path.join(root, 'semantic.json');
  const sourceProvenancePath = path.join(root, 'source.json');
  const deployment = strictSemanticFixtureManifest().deployments.head;
  const seed = {
    defaults: deployment.defaults || {},
    resources: deployment.resources || {},
    semantic: { bindings: deployment.bindings },
  };
  fs.writeFileSync(seedManifestPath, JSON.stringify(seed));
  fs.writeFileSync(semanticManifestPath, JSON.stringify(strictSemanticFixtureManifest()));
  fs.writeFileSync(sourceProvenancePath, JSON.stringify(sourceProvenanceFixture));
  const options = {
    baseUrl: 'https://example.test/kfp',
    label: 'fixture',
    outputDir: path.join(root, 'success'),
    pageNames: null,
    pages: [
      {
        actions: [{ type: 'waitForFunction', predicate: () => true }],
        name: 'fixture-page',
        path: '/#/fixture',
        semanticIdNormalization: {
          scopes: [
            {
              match: 'exact',
              minReplacements: 1,
              selector: '#root',
              semanticIds: ['run.training-1'],
            },
          ],
        },
        waitFor: '#ready',
      },
      { name: 'second-page', path: '/#/second', waitFor: '#ready', minimumCaptureHeight: 20 },
      { name: 'third-page', path: '/#/third', waitFor: '#ready' },
    ],
    revisionRole: 'head',
    semanticIdNormalizationMode: 'semantic-full-stack',
    seedManifestPath,
    semanticManifestPath,
    sourceProvenancePath,
    viewports: [{ width: 10, height: 10 }],
  };

  const successEvents = [];
  const success = await capture.captureScreenshots(options, {
    chromium: makeChromium(200, successEvents),
  });
  assert.equal(success.exitCode, 0);
  assert.equal(success.manifest.results.length, 4);
  assert.deepEqual(
    success.manifest.results.map((result) => result.filename),
    [
      'fixture-page-10x10.png',
      'second-page-10x10.png',
      'second-page-10x20.png',
      'third-page-10x10.png',
    ],
  );
  assert.ok(successEvents.includes('viewport:10x20'));
  assert.equal(success.manifest.results[0].sha256.length, 64);
  assert.equal(success.manifest.inputs.revisionRole, 'head');
  assert.equal(success.manifest.inputs.seedManifest.sha256.length, 64);
  assert.equal(success.manifest.inputs.semanticManifest.schemaVersion, 'ui-smoke-semantic/v3');
  assert.equal(success.manifest.inputs.sourceProvenance.schemaVersion, 'ui-smoke-source/v1');
  assert.equal(
    success.manifest.deterministicRendering.semanticIdNormalization.schemaVersion,
    'ui-smoke-id-normalization/v2',
  );
  assert.equal(
    success.manifest.deterministicRendering.semanticIdNormalization.mode,
    'semantic-full-stack',
  );
  assert.equal(success.manifest.results[0].semanticIdNormalization.complete, true);
  assert.equal(success.manifest.results[0].semanticIdNormalization.scopes.length, 1);
  assert.equal(success.manifest.results[0].semanticIdNormalization.totalReplacementCount, 1);
  assert.ok(successEvents.includes('goto:https://example.test/kfp/#/fixture'));
  assert.ok(successEvents.includes('goto:https://example.test/kfp/#/second'));
  assert.equal(successEvents.filter((event) => event === 'new-page').length, 4);
  assert.equal(successEvents.filter((event) => event === 'page-close').length, 4);
  assert.ok(successEvents.indexOf('init-css') < successEvents.indexOf('screenshot'));
  assert.ok(successEvents.indexOf('action') < successEvents.indexOf('semantic-id-normalization'));
  assert.ok(
    successEvents.indexOf('semantic-id-normalization') < successEvents.indexOf('screenshot'),
  );
  assert.ok(successEvents.indexOf('fonts') < successEvents.indexOf('screenshot'));

  await assert.rejects(
    capture.captureScreenshots({ ...options, pageNames: ['not-an-existing-page'] }),
    /Unknown page/,
  );
  assert.equal(
    JSON.parse(fs.readFileSync(path.join(options.outputDir, 'manifest.json'))).captureId,
    success.manifest.captureId,
  );
  for (const invalid of [
    { schemaVersion: sourceProvenanceFixture.schemaVersion },
    { ...sourceProvenanceFixture, fingerprint: 'invalid' },
  ]) {
    fs.writeFileSync(sourceProvenancePath, JSON.stringify(invalid));
    await assert.rejects(capture.captureScreenshots(options), /Capture provenance is invalid/);
    assert.equal(
      JSON.parse(fs.readFileSync(path.join(options.outputDir, 'manifest.json'))).captureId,
      success.manifest.captureId,
    );
  }
  fs.writeFileSync(sourceProvenancePath, JSON.stringify(sourceProvenanceFixture));
  fs.writeFileSync(seedManifestPath, JSON.stringify({ ...seed, defaults: { runId: 'other' } }));
  await assert.rejects(capture.captureScreenshots(options), /Seed routes do not match/);
  assert.equal(
    JSON.parse(fs.readFileSync(path.join(options.outputDir, 'manifest.json'))).captureId,
    success.manifest.captureId,
  );
  fs.writeFileSync(seedManifestPath, JSON.stringify(seed));
  const mismatch = strictSemanticFixtureManifest();
  mismatch.deployments.head.revision.commit = '0'.repeat(40);
  fs.writeFileSync(semanticManifestPath, JSON.stringify(mismatch));
  await assert.rejects(capture.captureScreenshots(options), /Head semantic revision/);
  fs.writeFileSync(semanticManifestPath, JSON.stringify(strictSemanticFixtureManifest()));
  fs.writeFileSync(
    seedManifestPath,
    JSON.stringify({ defaults: { pipelineId: 'fixture-pipeline' }, resources: {} }),
  );
  const browserOnly = await capture.captureScreenshots(
    {
      ...options,
      outputDir: path.join(root, 'browser-only'),
      semanticIdNormalizationMode: 'disabled-browser-compatibility',
      semanticManifestPath: null,
      sourceProvenancePath: null,
    },
    { chromium: makeChromium(200, []) },
  );
  assert.equal(browserOnly.exitCode, 0);
  assert.equal(
    browserOnly.manifest.deterministicRendering.semanticIdNormalization.mode,
    'disabled-browser-compatibility',
  );
  assert.deepEqual(browserOnly.manifest.results[0].semanticIdNormalization.scopes, []);

  for (const role of ['base', 'head']) {
    await require('../smoke-test-runner').captureRevision({
      label: role,
      normalizationMode: 'disabled-browser-compatibility',
      options: { viewports: '10x10' },
      outputDir: path.join(root, role),
      revisionRole: role,
      seedManifestPath,
      url: 'http://localhost:4000',
      runChildImpl: async (_command, args, { env }) => {
        const parsed = capture.parseCaptureOptions(args.slice(1), env);
        assert.equal(parsed.pageNames, null);
        const result = await capture.captureScreenshots(parsed, {
          chromium: makeChromium(200, []),
        });
        assert.equal(
          result.exitCode,
          0,
          JSON.stringify(result.manifest.results.filter((row) => row.status !== 'success')),
        );
        assert.deepEqual(
          new Set(result.manifest.results.map((row) => row.page)),
          capture.ORDINARY_REVISION_AWARE_PAGE_NAMES,
        );
      },
    });
  }
  fs.writeFileSync(seedManifestPath, JSON.stringify(seed));
  const failureEvents = [];
  const failure = await capture.captureScreenshots(
    {
      ...options,
      baseUrl: 'https://example.test/kfp/?code=privatevalue',
      outputDir: path.join(root, 'failure'),
    },
    { chromium: makeChromium(500, failureEvents) },
  );
  assert.equal(failure.exitCode, 1);
  assert.ok(!JSON.stringify(failure.manifest).includes('privatevalue'));
  assert.equal(failure.manifest.results[0].status, 'failed');
  assert.match(failure.manifest.results[0].error, /HTTP 500/);
  assert.equal(failureEvents.includes('screenshot'), false);
});

test('revision-aware capture fails malformed or missing seed manifests before browser launch', async (t) => {
  const root = fixtureDirectory(t);
  const semanticManifestPath = path.join(root, 'semantic.json');
  fs.writeFileSync(semanticManifestPath, JSON.stringify({ schemaVersion: 'ui-smoke-semantic/v3' }));
  const sourceProvenancePath = path.join(root, 'source.json');
  fs.writeFileSync(sourceProvenancePath, JSON.stringify(sourceProvenanceFixture));
  const malformedSeedPath = path.join(root, 'malformed-seed.json');
  fs.writeFileSync(malformedSeedPath, '{not-json');
  let launchCalls = 0;
  const chromium = {
    async launch() {
      launchCalls += 1;
      throw new Error('browser must not launch for an invalid seed manifest');
    },
  };

  for (const [name, seedManifestPath] of [
    ['missing', path.join(root, 'missing-seed.json')],
    ['malformed', malformedSeedPath],
  ]) {
    const run = await capture.captureScreenshots(
      {
        baseUrl: 'https://example.test/kfp',
        label: name,
        outputDir: path.join(root, name),
        pageNames: ['executions-to-runs'],
        revisionRole: 'head',
        seedManifestPath,
        semanticIdNormalizationMode: 'semantic-full-stack',
        semanticManifestPath,
        sourceProvenancePath,
        viewports: [{ width: 10, height: 10 }],
      },
      { chromium },
    );

    assert.equal(run.exitCode, 1);
    assert.equal(run.manifest.results.length, 1);
    assert.equal(run.manifest.results[0].semanticScenario, 'executions-to-runs');
    assert.equal(run.manifest.results[0].status, 'failed');
    assert.equal(run.manifest.results[0].captureValidity, 'seed_failure');
    assert.match(run.manifest.fatalErrors.join(' '), /Seed manifest is invalid/);
    assert.equal(run.manifest.inputs.seedManifest, null);
  }
  assert.equal(launchCalls, 0);
});

test('comparison rejects matching PNG directories without capture manifests', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputDir = path.join(root, 'comparison');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  await Promise.all([
    writePng(path.join(mainDir, 'pipelines-10x10.png')),
    writePng(path.join(prDir, 'pipelines-10x10.png')),
  ]);

  const run = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir));
  assert.equal(run.exitCode, 1);
  assert.match(run.summary.fatalErrors[0], /Both capture manifests are required/);
  assert.equal(fs.existsSync(path.join(outputDir, 'summary.json')), true);
});

test('manifest comparison ignores stale unlisted PNGs and cleans managed outputs', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputDir = path.join(root, 'comparison');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  fs.mkdirSync(outputDir);

  const filename = 'pipelines-10x10.png';
  await Promise.all([
    writePng(path.join(mainDir, filename)),
    writePng(path.join(prDir, filename)),
    writePng(path.join(mainDir, 'stale-10x10.png')),
  ]);
  writeCaptureManifest(mainDir, [captureResult(filename)], '<script>alert("base")</script>', {
    captureId: 'base-capture',
  });
  writeCaptureManifest(prDir, [captureResult(filename)], 'head & "revision"', {
    captureId: 'head-capture',
  });
  fs.writeFileSync(path.join(outputDir, 'old-10x10.png'), 'old comparison');
  fs.writeFileSync(path.join(outputDir, 'notes-10x10.png'), 'unmanaged');
  fs.writeFileSync(
    path.join(outputDir, 'summary.json'),
    JSON.stringify({ results: [{ filename: 'old-10x10.png' }] }),
  );
  fs.writeFileSync(
    path.join(outputDir, '.managed-outputs.json'),
    JSON.stringify({ schemaVersion: 1, filenames: ['old-10x10.png'] }),
  );

  const run = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir), {
    looksSame: equalAnalysis,
  });

  assert.equal(run.exitCode, 0);
  assert.equal(run.summary.sourceMode, 'manifest');
  assert.equal(run.summary.results.length, 1);
  assert.equal(run.summary.results[0].filename, filename);
  assert.equal(run.summary.results[0].diffPercent, 0);
  const mainManifest = fs.readFileSync(path.join(mainDir, 'manifest.json'));
  const prManifest = fs.readFileSync(path.join(prDir, 'manifest.json'));
  assert.equal(run.summary.captures.base.captureId, 'base-capture');
  assert.equal(run.summary.captures.head.captureId, 'head-capture');
  assert.equal(
    run.summary.captures.base.manifestSha256,
    crypto.createHash('sha256').update(mainManifest).digest('hex'),
  );
  assert.equal(
    run.summary.captures.head.manifestSha256,
    crypto.createHash('sha256').update(prManifest).digest('hex'),
  );
  assert.equal(run.summary.captures.base.manifestSizeBytes, mainManifest.length);
  assert.equal(run.summary.captures.head.manifestSizeBytes, prManifest.length);
  assert.deepEqual(run.summary.captures.base.requiredFilenames, [filename]);
  assert.deepEqual(run.summary.captures.head.requiredFilenames, [filename]);
  assert.equal(run.summary.captures.base.inputs.revisionRole, 'base');
  assert.equal(run.summary.captures.head.inputs.revisionRole, 'head');
  assert.deepEqual(
    run.summary.captures.base.inputs.semanticManifest,
    run.summary.captures.head.inputs.semanticManifest,
  );
  assert.equal(fs.existsSync(path.join(outputDir, filename)), true);
  assert.equal(fs.existsSync(path.join(outputDir, 'old-10x10.png')), false);
  assert.equal(fs.existsSync(path.join(outputDir, 'notes-10x10.png')), true);
  assert.equal(run.reportPath, path.join(outputDir, 'report.html'));
  const report = fs.readFileSync(run.reportPath, 'utf8');
  assert.match(report, /^<!doctype html>/);
  assert.equal(report.includes('<script>alert("base")</script>'), false);
  assert.match(report, /&lt;script&gt;alert\(&quot;base&quot;\)&lt;\/script&gt;/);
  assert.match(report, /head &amp; &quot;revision&quot;/);
  assert.match(report, /Comparison validity<\/strong>valid/);
  assert.match(report, /Status: success/);
  assert.match(report, /0\.0000% visual difference/);
  assert.match(report, /Highlighted comparison/);
  assert.equal((report.match(/<img src="data:image\/png;base64,/g) || []).length, 5);
  assert.equal((report.match(/<a href="data:image\/png;base64,/g) || []).length, 5);
  assert.doesNotMatch(report, /(?:href|src)="https?:/);

  fs.writeFileSync(run.reportPath, '<!doctype html><p>stale managed report</p>');
  const rerun = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir), {
    looksSame: equalAnalysis,
  });
  const regeneratedReport = fs.readFileSync(rerun.reportPath, 'utf8');
  assert.equal(regeneratedReport.includes('stale managed report'), false);
  assert.equal(regeneratedReport, report);
  assert.deepEqual(
    JSON.parse(fs.readFileSync(path.join(outputDir, '.managed-outputs.json'), 'utf8')),
    {
      schemaVersion: 2,
      artifacts: ['report.html', 'summary.json'],
      filenames: [
        'pipelines-10x10--base.png',
        'pipelines-10x10--head.png',
        'pipelines-10x10--overlay.png',
        'pipelines-10x10--raw-diff.png',
        filename,
      ],
    },
  );
});

test('comparison cleanup rejects non-empty unowned output directories', (t) => {
  const outputDir = fixtureDirectory(t);
  const unrelatedPath = path.join(outputDir, 'pipelines-10x10.png');
  fs.writeFileSync(unrelatedPath, 'keep-me');

  assert.throws(
    () => comparison.cleanComparisonOutputs(outputDir, ['pipelines-10x10.png']),
    /non-empty unowned comparison directory/,
  );
  assert.equal(fs.readFileSync(unrelatedPath, 'utf8'), 'keep-me');

  const legacyOutputDir = path.join(fixtureDirectory(t), 'legacy-comparison');
  fs.mkdirSync(legacyOutputDir);
  fs.writeFileSync(path.join(legacyOutputDir, 'old-10x10.png'), 'managed image');
  fs.writeFileSync(path.join(legacyOutputDir, 'summary.json'), 'managed summary');
  fs.writeFileSync(path.join(legacyOutputDir, 'report.html'), 'unmanaged report');
  fs.writeFileSync(
    path.join(legacyOutputDir, '.managed-outputs.json'),
    JSON.stringify({ schemaVersion: 1, filenames: ['old-10x10.png'] }),
  );

  assert.throws(
    () => comparison.cleanComparisonOutputs(legacyOutputDir, ['next-10x10.png']),
    /unmanaged comparison output: report\.html/,
  );
  assert.equal(
    fs.readFileSync(path.join(legacyOutputDir, 'old-10x10.png'), 'utf8'),
    'managed image',
  );
  assert.equal(
    fs.readFileSync(path.join(legacyOutputDir, 'summary.json'), 'utf8'),
    'managed summary',
  );
  assert.equal(
    fs.readFileSync(path.join(legacyOutputDir, 'report.html'), 'utf8'),
    'unmanaged report',
  );
});

test('optional unavailable captures are recorded as skipped without failing comparison', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputDir = path.join(root, 'comparison');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);

  const requiredFilename = 'pipelines-10x10.png';
  const optionalFilename = 'artifact-lineage-10x10.png';
  await Promise.all([
    writePng(path.join(mainDir, requiredFilename)),
    writePng(path.join(prDir, requiredFilename)),
  ]);
  writeCaptureManifest(
    mainDir,
    [
      captureResult(requiredFilename),
      captureResult(optionalFilename, { required: false, status: 'skipped', reason: 'no data' }),
    ],
    'base',
  );
  writeCaptureManifest(
    prDir,
    [
      captureResult(requiredFilename),
      captureResult(optionalFilename, { required: false, status: 'skipped', reason: 'no data' }),
    ],
    'head',
  );

  const run = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir), {
    looksSame: equalAnalysis,
  });
  assert.equal(run.exitCode, 0);
  assert.equal(run.summary.stats.success, 1);
  assert.equal(run.summary.stats.skipped, 1);
  assert.equal(run.summary.valid, true);
});

test('required skipped captures fail and still produce summary.json', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputDir = path.join(root, 'comparison');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  const filename = 'pipelines-10x10.png';
  await writePng(path.join(mainDir, filename));
  writeCaptureManifest(mainDir, [captureResult(filename)], 'base');
  writeCaptureManifest(
    prDir,
    [captureResult(filename, { status: 'skipped', reason: 'selector missing' })],
    'head',
  );

  const run = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir));
  assert.equal(run.exitCode, 1);
  assert.equal(run.summary.stats.failed, 1);
  assert.equal(run.summary.results[0].failureType, 'capture');
  assert.equal(fs.existsSync(path.join(outputDir, 'summary.json')), true);
});

test('comparison rejects identical capture IDs and inconsistent completion metadata', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputDir = path.join(root, 'comparison');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  const filename = 'pipelines-10x10.png';
  await Promise.all([writePng(path.join(mainDir, filename)), writePng(path.join(prDir, filename))]);
  writeCaptureManifest(mainDir, [captureResult(filename)], 'base', { captureId: 'same' });
  writeCaptureManifest(prDir, [captureResult(filename)], 'head', { captureId: 'same' });

  const sameCapture = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir));
  assert.equal(sameCapture.exitCode, 1);
  assert.match(sameCapture.summary.fatalErrors[0], /same captureId/);

  writeCaptureManifest(prDir, [captureResult(filename)], 'head');
  const manifestPath = path.join(prDir, 'manifest.json');
  const malformed = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
  malformed.complete = false;
  fs.writeFileSync(manifestPath, JSON.stringify(malformed));
  const inconsistent = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir));
  assert.equal(inconsistent.exitCode, 1);
  assert.match(inconsistent.summary.fatalErrors[0], /inconsistent completion metadata/);
});

test('real image analysis compares every pixel because capture CSS hides carets', async (t) => {
  const root = fixtureDirectory(t);
  const mainPath = path.join(root, 'main.png');
  const prPath = path.join(root, 'pr.png');
  await Promise.all([writePng(mainPath, 10, 10, '#000000'), writePng(prPath, 10, 10, '#ffffff')]);

  const analysis = await comparison.analyzeDiff(mainPath, prPath, comparisonOptions('', '', ''));
  assert.equal(analysis.diffPercent, 100);
});

test('missing, stale, corrupt, dimension-mismatched, and null-analysis images fail closed', async (t) => {
  const scenarios = [
    {
      name: 'missing',
      expectedType: 'missing',
      mutate: ({ prPath }) => fs.unlinkSync(prPath),
      analyze: equalAnalysis,
    },
    {
      name: 'stale',
      expectedType: 'stale',
      mutate: ({ prPath }) => {
        const old = new Date(Date.now() - 60_000);
        fs.utimesSync(prPath, old, old);
      },
      analyze: equalAnalysis,
    },
    {
      name: 'post-window timestamp',
      expectedType: 'stale',
      mutate: ({ prPath }) => {
        const future = new Date(Date.now() + 60_000);
        fs.utimesSync(prPath, future, future);
      },
      analyze: equalAnalysis,
    },
    {
      name: 'content replaced',
      expectedType: 'integrity',
      mutate: async ({ prPath }) => writePng(prPath, 10, 10, '#ff0000'),
      analyze: equalAnalysis,
    },
    {
      name: 'corrupt',
      expectedType: 'corrupt',
      mutate: ({ prPath }) => fs.writeFileSync(prPath, 'not a PNG'),
      analyze: equalAnalysis,
      refreshManifest: true,
    },
    {
      name: 'dimension mismatch',
      expectedType: 'dimension-mismatch',
      mutate: async ({ prPath }) => writePng(prPath, 12, 10),
      analyze: equalAnalysis,
      refreshManifest: true,
    },
    {
      name: 'null analysis',
      expectedType: 'analysis',
      mutate: () => {},
      analyze: async () => ({ equal: false, diffBounds: null, diffClusters: [] }),
    },
  ];

  for (const scenario of scenarios) {
    await t.test(scenario.name, async () => {
      const root = fs.mkdtempSync(path.join(os.tmpdir(), 'ui-smoke-failure-'));
      try {
        const mainDir = path.join(root, 'main');
        const prDir = path.join(root, 'pr');
        const outputDir = path.join(root, 'comparison');
        fs.mkdirSync(mainDir);
        fs.mkdirSync(prDir);
        const filename = 'pipelines-10x10.png';
        const mainPath = path.join(mainDir, filename);
        const prPath = path.join(prDir, filename);
        await Promise.all([writePng(mainPath), writePng(prPath)]);
        writeCaptureManifest(mainDir, [captureResult(filename)], 'base');
        writeCaptureManifest(prDir, [captureResult(filename)], 'head');
        await scenario.mutate({ mainPath, prPath });
        if (scenario.refreshManifest) {
          writeCaptureManifest(prDir, [captureResult(filename)], 'head');
        }

        const run = await comparison.runComparison(comparisonOptions(mainDir, prDir, outputDir), {
          looksSame: scenario.analyze,
        });
        assert.equal(run.exitCode, 1);
        assert.equal(run.summary.stats.failed, 1);
        assert.equal(run.summary.results[0].failureType, scenario.expectedType);
        if (scenario.expectedType === 'missing') {
          assert.equal(run.summary.results[0].captureValidity, 'infrastructure_failure');
        }
        assert.equal(fs.existsSync(path.join(outputDir, 'summary.json')), true);
      } finally {
        fs.rmSync(root, { force: true, recursive: true });
      }
    });
  }
});

test('diff and fail thresholds use the same strict boundary and summary is written before failure', async (t) => {
  const root = fixtureDirectory(t);
  const mainDir = path.join(root, 'main');
  const prDir = path.join(root, 'pr');
  const outputAtBoundary = path.join(root, 'at-boundary');
  const outputAboveBoundary = path.join(root, 'above-boundary');
  fs.mkdirSync(mainDir);
  fs.mkdirSync(prDir);
  const filename = 'pipelines-10x10.png';
  await Promise.all([writePng(path.join(mainDir, filename)), writePng(path.join(prDir, filename))]);
  writeCaptureManifest(mainDir, [captureResult(filename)], 'base');
  writeCaptureManifest(prDir, [captureResult(filename)], 'head');
  const fivePercentAnalysis = async () => ({
    equal: false,
    differentPixels: 5,
    totalPixels: 100,
    diffBounds: { left: 0, top: 0, right: 1, bottom: 1 },
    diffClusters: [{ left: 0, top: 0, right: 1, bottom: 1 }],
  });

  const atBoundary = await comparison.runComparison(
    comparisonOptions(mainDir, prDir, outputAtBoundary, {
      diffThreshold: 5,
      failThreshold: 5,
      failThresholdRaw: '5',
    }),
    { looksSame: fivePercentAnalysis },
  );
  assert.equal(atBoundary.exitCode, 0);
  assert.equal(atBoundary.summary.results[0].hasVisualDiff, false);
  assert.equal(atBoundary.summary.results[0].diffRegionCount, 0);
  assert.equal(atBoundary.summary.results[0].exceedsFailThreshold, false);

  const aboveBoundary = await comparison.runComparison(
    comparisonOptions(mainDir, prDir, outputAboveBoundary, {
      diffThreshold: 4,
      failThreshold: 4,
      failThresholdRaw: '4',
    }),
    { looksSame: fivePercentAnalysis },
  );
  assert.equal(aboveBoundary.exitCode, 1);
  assert.equal(aboveBoundary.summary.results[0].hasVisualDiff, true);
  assert.equal(aboveBoundary.summary.results[0].diffRegionCount, 1);
  assert.equal(aboveBoundary.summary.results[0].exceedsFailThreshold, true);
  assert.equal(fs.existsSync(path.join(outputAboveBoundary, filename)), true);
  assert.equal(fs.existsSync(path.join(outputAboveBoundary, 'summary.json')), true);
});

test('invalid comparison options still write a failing summary', async (t) => {
  const root = fixtureDirectory(t);
  const outputDir = path.join(root, 'comparison');
  const run = await comparison.runComparison(
    comparisonOptions(path.join(root, 'main'), path.join(root, 'pr'), outputDir, {
      diffThreshold: Number.NaN,
    }),
  );
  assert.equal(run.exitCode, 1);
  assert.equal(run.summary.valid, false);
  assert.match(run.summary.fatalErrors[0], /Invalid diff threshold/);
  assert.equal(fs.existsSync(path.join(outputDir, 'summary.json')), true);

  const tooHigh = await comparison.runComparison(
    comparisonOptions(path.join(root, 'main'), path.join(root, 'pr'), path.join(root, 'too-high'), {
      diffThreshold: 101,
      failThreshold: 101,
      failThresholdRaw: '101',
    }),
  );
  assert.equal(tooHigh.exitCode, 1);
  assert.equal(tooHigh.summary.fatalErrors.length, 2);
  assert.ok(tooHigh.summary.fatalErrors.every((error) => error.startsWith('Invalid')));
});

test('direct thresholds distinguish none, blanks and zero', () => {
  const parse = (v) =>
    comparison.parseComparisonOptions(v === undefined ? [] : ['--fail-threshold', v], {});
  assert.equal(parse().failThreshold, 0);
  assert.equal(parse('0').failThreshold, 0);
  assert.equal(parse('none').failThreshold, null);
  for (const v of ['', '  '])
    assert.match(
      comparison.validateComparisonOptions(parse(v)).join(' '),
      /Invalid fail threshold/,
    );
});
test('refuses dangling screenshot links before deleting prior captures', (t) => {
  const dir = fixtureDirectory(t);
  const old = 'old-10x10.png';
  const next = 'new-10x10.png';
  capture.cleanCaptureOutputs(dir, [old]);
  fs.writeFileSync(path.join(dir, old), 'prior capture');
  fs.symlinkSync('missing-target', path.join(dir, next));
  assert.throws(() => capture.cleanCaptureOutputs(dir, [next]), /unmanaged capture/);
  assert.equal(fs.readFileSync(path.join(dir, old), 'utf8'), 'prior capture');
});
test('direct comparison rejects non-regular manifests before reading them', (t) => {
  const dir = fixtureDirectory(t);
  const manifest = path.join(dir, 'manifest.json');
  fs.symlinkSync('missing', manifest);
  assert.throws(() => comparison.buildComparisonPlan(dir, dir), /bounded regular/);
  fs.unlinkSync(manifest);
  fs.mkdirSync(manifest);
  assert.throws(() => comparison.buildComparisonPlan(dir, dir), /bounded regular/);
});
