const { execFileSync } = require('child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');
const { COMPONENTS } = require('./detect-changes.js');
const { componentsForRevision, revisionUsesMetadataService } = require('./smoke-test-runner.js');

const root = path.resolve(__dirname, '../../..');

describe('UI smoke backend build inventory', () => {
  it('selects only image sources deployed by the current native revision', () => {
    const components = componentsForRevision(root);
    for (const component of components) {
      expect(fs.existsSync(path.join(root, component.dockerfile)), component.name).toBe(true);
    }
    for (const removed of ['cache-server', 'metadata-writer', 'metadata-envoy', 'visualization']) {
      expect(components.map(({ name }) => name)).not.toContain(removed);
    }
    expect(revisionUsesMetadataService(root)).toBe(false);
  });

  it('retains native v2 runtime and viewer components plus historical build descriptors', () => {
    expect(componentsForRevision(root).map(({ name }) => name)).toEqual(
      expect.arrayContaining([
        'apiserver',
        'persistence-agent',
        'scheduledworkflow',
        'viewercontroller',
        'driver',
        'launcher',
      ]),
    );
    expect(COMPONENTS.map(({ name }) => name)).toEqual(
      expect.arrayContaining([
        'cache-server',
        'metadata-writer',
        'metadata-envoy',
        'visualization',
      ]),
    );
  });
});

describe('UI smoke change detection CLI', () => {
  let repository;

  beforeEach(() => {
    repository = fs.mkdtempSync(path.join(os.tmpdir(), 'ui-smoke-base-'));
    const git = (...args) => execFileSync('git', args, { cwd: repository, stdio: 'pipe' });
    git('init', '--initial-branch=main');
    git(
      '-c',
      'user.name=Test Fixture',
      '-c',
      'user.email=fixture@example.invalid',
      'commit',
      '--allow-empty',
      '-m',
      'Base fixture',
    );
    git('checkout', '-b', 'feature');
    fs.mkdirSync(path.join(repository, 'frontend/src'), { recursive: true });
    fs.writeFileSync(path.join(repository, 'frontend/src/change.ts'), 'export {};\n');
    git('add', '.');
    git(
      '-c',
      'user.name=Test Fixture',
      '-c',
      'user.email=fixture@example.invalid',
      'commit',
      '-m',
      'Frontend fixture',
    );
  });

  afterEach(() => {
    fs.rmSync(repository, { recursive: true, force: true });
  });

  it('compares against main by default without a master branch', () => {
    const output = execFileSync(process.execPath, [path.join(__dirname, 'detect-changes.js')], {
      cwd: repository,
      encoding: 'utf8',
    });
    expect(JSON.parse(output)).toMatchObject({ baseRef: 'main', changedFiles: ['frontend/src/change.ts'], frontendChanged: true, backendChanged: false });
  });

  it('honors an explicit base override', () => {
    const output = execFileSync(
      process.execPath,
      [path.join(__dirname, 'detect-changes.js'), '--base', 'HEAD'],
      {
        cwd: repository,
        encoding: 'utf8',
      },
    );
    expect(JSON.parse(output)).toMatchObject({ baseRef: 'HEAD', changedFiles: [], frontendChanged: false });
  });
});
