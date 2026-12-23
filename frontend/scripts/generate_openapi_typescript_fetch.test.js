const { spawnSync } = require('node:child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');

const {
  createSharedOpenApiSupportSource,
  prepareTarget,
  dedupeGeneratedOpenApiSupportFiles,
  generateTargetsParallel,
  ensureImageAvailable,
  normalizeGeneratedTypeScriptSource,
  resolvePrettierModule,
  runPool,
  resolveTargets,
} = require('./generate_openapi_typescript_fetch.js');

describe('generate_openapi_typescript_fetch', () => {
  describe('generator image acquisition', () => {
    it('awaits recovery from a registry 502 before preparing any output', async () => {
      const events = [];
      const pull = async () => {
        events.push('pull');
        if (events.length === 1) {
          throw Object.assign(new Error('pull failed'), {
            stderr: 'unexpected status: 502 Bad Gateway',
          });
        }
      };
      await generateTargetsParallel('/fake', ['v2:experiment'], 1, {
        pullImage: () =>
          ensureImageAvailable(
            () => false,
            pull,
            async (ms) => events.push(ms),
          ),
        prepare: () => events.push('prepare'),
        dockerGenerate: async () => events.push('generate'),
        postProcess: () => {},
      });
      expect(events).toEqual(['pull', 5000, 'pull', 'prepare', 'generate']);
    });

    it.each([
      ['503 Service Unavailable', 3],
      ['net/http: TLS handshake timeout', 3],
      ['Client.Timeout exceeded while awaiting headers', 3],
      ['context deadline exceeded', 3],
      ['EOF', 3],
      ['Get "https://registry.example": EOF', 3],
      ['unexpected status: 500 Internal Server Error', 3],
      ['unexpected status code 500', 3],
      ['500', 3],
      ['manifest unknown: image:500', 1],
      ['unauthorized: access denied to EOF-team', 1],
      ['unauthorized: access denied', 1],
      ['manifest unknown', 1],
    ])('bounds attempts for %s', async (stderr, expected) => {
      let calls = 0;
      const pull = async () => {
        calls++;
        throw Object.assign(new Error('pull failed'), { stderr });
      };
      await expect(
        ensureImageAvailable(
          () => false,
          pull,
          async () => {},
        ),
      ).rejects.toThrow(stderr);
      expect(calls).toBe(expected);
    });

    it('waits five and fifteen seconds before retrying', async () => {
      const delays = [];
      await expect(
        ensureImageAvailable(
          () => false,
          async () => {
            throw new Error('unexpected EOF');
          },
          async (ms) => delays.push(ms),
        ),
      ).rejects.toThrow('unexpected EOF');
      expect(delays).toEqual([5000, 15000]);
    });

    it('shows single-target pull progress and preserves output on failure', () => {
      const root = fs.mkdtempSync(path.join(os.tmpdir(), 'kfp-single-pull-'));
      try {
        const script = path.join(root, 'frontend/scripts/generate_openapi_typescript_fetch.js');
        const sentinel = path.join(root, 'frontend/src/apisv2/experiment/keep.ts');
        fs.mkdirSync(path.dirname(script), { recursive: true });
        fs.mkdirSync(path.dirname(sentinel), { recursive: true });
        fs.copyFileSync(require.resolve('./generate_openapi_typescript_fetch.js'), script);
        fs.writeFileSync(sentinel, 'original');
        fs.writeFileSync(
          path.join(root, 'docker'),
          `#!/bin/sh
case "$1" in
  --version) exit 0 ;;
  image) exit 1 ;;
  pull) echo "Downloading layer"; echo "manifest unknown" >&2; exit 1 ;;
esac
exit 2
`,
          { mode: 0o755 },
        );
        const result = spawnSync(process.execPath, [script, 'v2:experiment'], {
          env: { ...process.env, PATH: root },
          encoding: 'utf8',
        });
        expect(result.status).toBe(1);
        expect(result.stdout).toContain('Downloading layer');
        expect(result.stderr).toContain('manifest unknown');
        expect(fs.readFileSync(sentinel, 'utf8')).toBe('original');
      } finally {
        fs.rmSync(root, { recursive: true, force: true });
      }
    });

    it('does not pull a cached image', async () => {
      await ensureImageAvailable(
        () => true,
        () => {
          throw new Error('unexpected pull');
        },
      );
    });
  });

  it.each([
    ['v2:artifact', 'frontend/src'],
    ['v2:artifact-server', 'frontend/server/src/generated'],
  ])('removes only the selected output tree for %s', (target, parent) => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'kfp-api-cleanup-'));
    // Include apisv2 in the checkout path to catch replacement of the root
    // rather than the target's relative directory.
    const root = path.join(temp, 'apisv2', 'checkout');
    try {
      for (const version of ['apisv2', 'apisv2beta1']) {
        for (const resource of ['artifact', 'experiment']) {
          const dir = path.join(root, parent, version, resource);
          fs.mkdirSync(dir, { recursive: true });
          fs.writeFileSync(path.join(dir, 'keep.ts'), 'sentinel');
        }
      }
      fs.mkdirSync(path.join(root, 'backend/api/v2/swagger'), { recursive: true });
      fs.mkdirSync(path.join(root, 'frontend'), { recursive: true });
      fs.writeFileSync(path.join(root, 'backend/api/v2/swagger/artifact.swagger.json'), '{}');
      fs.writeFileSync(path.join(root, 'frontend/swagger-config.json'), '{}');
      prepareTarget(root, target);
      expect(fs.existsSync(path.join(root, parent, 'apisv2', 'artifact'))).toBe(false);
      expect(fs.readFileSync(path.join(root, parent, 'apisv2beta1', 'artifact/keep.ts'), 'utf8')).toBe('sentinel');
      for (const version of ['apisv2', 'apisv2beta1']) {
        expect(fs.readFileSync(path.join(root, parent, version, 'experiment/keep.ts'), 'utf8')).toBe('sentinel');
      }
      expect(fs.existsSync(path.join(root, 'backend/api/v2/swagger/artifact.swagger.json'))).toBe(true);
    } finally {
      fs.rmSync(temp, { recursive: true, force: true });
    }
  });

  it('resolves the frontend-local prettier module', () => {
    const repoRoot = path.resolve(__dirname, '..', '..');
    const prettier = resolvePrettierModule(repoRoot);

    expect(prettier).toBeTruthy();
    expect(typeof prettier.format).toBe('function');
  });

  it('rewrites server fetch types without touching other output', () => {
    const original = `
credentials?: RequestCredentials;
export type FetchAPI = WindowOrWorkerGlobalScope['fetch'];
private fetchApi = async (url: string, init: RequestInit) => {
`;

    const updated = normalizeGeneratedTypeScriptSource(original, {
      nodeCompatibleFetchTypes: true,
    });

    expect(updated).toContain("credentials?: RequestInit['credentials'];");
    expect(updated).toContain(
      'export type FetchAPI = (input: string, init: RequestInit) => Promise<Response>;',
    );
    expect(updated).toContain(
      'private fetchApi = async (url: string, init: RequestInit): Promise<Response> => {',
    );
  });

  describe('runPool', () => {
    it('limits concurrency to the specified bound', async () => {
      let running = 0;
      let peak = 0;
      const tasks = Array.from({ length: 6 }, () => async () => {
        running++;
        peak = Math.max(peak, running);
        await new Promise((r) => setTimeout(r, 10));
        running--;
      });

      await runPool(tasks, 2);

      expect(peak).toBeLessThanOrEqual(2);
    });

    it('runs all tasks to completion', async () => {
      const results = [];
      const tasks = Array.from({ length: 5 }, (_, i) => async () => {
        results.push(i);
      });

      await runPool(tasks, 3);

      expect(results).toHaveLength(5);
      expect(results.sort()).toEqual([0, 1, 2, 3, 4]);
    });

    it('propagates the first task failure', async () => {
      const tasks = [
        async () => {},
        async () => {
          throw new Error('task 1 failed');
        },
        async () => {},
      ];

      await expect(runPool(tasks, 2)).rejects.toThrow('task 1 failed');
    });

    it('stops dequeuing new tasks after a failure', async () => {
      const started = [];
      const tasks = Array.from({ length: 6 }, (_, i) => async () => {
        started.push(i);
        if (i === 1) throw new Error('fail');
        await new Promise((r) => setTimeout(r, 50));
      });

      await expect(runPool(tasks, 2)).rejects.toThrow('fail');

      expect(started).toContain(0);
      expect(started).toContain(1);
      for (let i = 2; i < 6; i++) {
        expect(started).not.toContain(i);
      }
    });

    it('waits for in-flight tasks to complete before rejecting', async () => {
      const completed = [];
      const tasks = [
        async () => {
          await new Promise((r) => setTimeout(r, 50));
          completed.push(0);
        },
        async () => {
          throw new Error('fail');
        },
      ];

      await expect(runPool(tasks, 2)).rejects.toThrow('fail');

      expect(completed).toContain(0);
    });

    it('handles a single task', async () => {
      let called = false;
      await runPool(
        [
          async () => {
            called = true;
          },
        ],
        4,
      );
      expect(called).toBe(true);
    });

    it('handles empty task list', async () => {
      await expect(runPool([], 4)).resolves.toBeUndefined();
    });
  });

  describe('generateTargetsParallel', () => {
    let logSpy;
    let errorSpy;
    let stderrSpy;

    beforeEach(() => {
      logSpy = vi.spyOn(console, 'log').mockImplementation(() => {});
      errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
      stderrSpy = vi.spyOn(process.stderr, 'write').mockImplementation(() => true);
    });

    afterEach(() => {
      vi.restoreAllMocks();
    });

    it('does not clean later targets when an early target fails', async () => {
      const prepared = [];

      await expect(
        generateTargetsParallel('/fake', ['v2:experiment', 'v2:recurringrun', 'v2:pipeline'], 1, {
          prepare: (_rr, tk) => prepared.push(tk),
          dockerGenerate: async (_rr, tk) => {
            if (tk === 'v2:experiment') throw new Error('gen fail');
          },
          postProcess: () => {},
          pullImage: () => {},
        }),
      ).rejects.toThrow('gen fail');

      expect(prepared).toEqual(['v2:experiment']);
    });

    it('post-processes successful targets even when a later target fails', async () => {
      const postProcessed = [];

      await expect(
        generateTargetsParallel('/fake', ['v2:experiment', 'v2:recurringrun', 'v2:pipeline'], 2, {
          prepare: () => {},
          dockerGenerate: async (_rr, tk) => {
            if (tk === 'v2:recurringrun') throw new Error('gen fail');
            await new Promise((r) => setTimeout(r, 10));
          },
          postProcess: (_rr, tk) => postProcessed.push(tk),
          pullImage: () => {},
        }),
      ).rejects.toThrow('gen fail');

      expect(postProcessed).toContain('v2:experiment');
      expect(postProcessed).not.toContain('v2:recurringrun');
      expect(postProcessed).not.toContain('v2:pipeline');
    });

    it('runs the full prepare-generate-postprocess lifecycle per target', async () => {
      const events = [];

      await generateTargetsParallel('/fake', ['v2:experiment', 'v2:recurringrun'], 1, {
        prepare: (_rr, tk) => events.push(`prepare:${tk}`),
        dockerGenerate: async (_rr, tk) => events.push(`generate:${tk}`),
        postProcess: (_rr, tk) => events.push(`postprocess:${tk}`),
        pullImage: () => events.push('pull'),
      });

      expect(events).toEqual([
        'pull',
        'prepare:v2:experiment',
        'generate:v2:experiment',
        'postprocess:v2:experiment',
        'prepare:v2:recurringrun',
        'generate:v2:recurringrun',
        'postprocess:v2:recurringrun',
      ]);
    });
  });

  it('preserves modern TypeScript syntax under the current formatter', () => {
    const original = `
import type { Foo } from './Foo';

export class ResponseError extends Error {
  override name: "ResponseError" = "ResponseError";
}
`;

    const updated = normalizeGeneratedTypeScriptSource(original);

    expect(updated).toContain("import type { Foo } from './Foo';");
    expect(updated).toContain('override name: "ResponseError" = "ResponseError";');
  });

  describe('shared OpenAPI support dedupe', () => {
    it('normalizes version-specific generated comments out of shared support files', () => {
      const runStatus = `
/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/run.proto
 * No description provided.
 */

import { mapValues } from '../runtime';
import type { ProtobufAny } from './ProtobufAny';

/**
 *
 */
export interface GoogleRpcStatus {
  /**
   *
   */
  code?: number;
}
`;
      const v2Status = `
/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/run.proto
 * No description provided.
 */

import { mapValues } from '../runtime';
import type { ProtobufAny } from './ProtobufAny';

/**
 * Richer status docs in v2.
 */
export interface GoogleRpcStatus {
  /**
   * The status code.
   */
  code?: number;
}
`;

      const normalizedRun = createSharedOpenApiSupportSource(runStatus);
      const normalizedV2 = createSharedOpenApiSupportSource(v2Status);

      expect(normalizedRun).toEqual(normalizedV2);
      expect(normalizedRun).not.toContain('backend/api/');
      expect(normalizedRun).not.toContain('/**');
      expect(normalizedRun).toContain('export interface GoogleRpcStatus');
      expect(normalizedRun).toContain('\n  code?: number;');
      expect(normalizedRun).not.toContain('\n    code?: number;');
    });

    it('rewrites generated client and server support files to shared re-export shims', () => {
      const tempRepoRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'openapi-dedupe-'));
      const write = (relativePath, source) => {
        const filePath = path.join(tempRepoRoot, relativePath);
        fs.mkdirSync(path.dirname(filePath), { recursive: true });
        fs.writeFileSync(filePath, source);
      };

      try {
        write(
          'frontend/src/apisv2/run/runtime.ts',
          `/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/run.proto
 */

export const BASE_PATH = 'http://localhost';
`,
        );
        write(
          'frontend/src/apisv2/run/models/ProtobufAny.ts',
          `/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/run.proto
 */

import { mapValues } from '../runtime';

/**
 * Shared protobuf any docs.
 */
export interface ProtobufAny {
  type?: string;
}
`,
        );
        write(
          'frontend/src/apisv2/run/models/GoogleRpcStatus.ts',
          `/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/run.proto
 */

import { mapValues } from '../runtime';
import type { ProtobufAny } from './ProtobufAny';

/**
 * Status docs.
 */
export interface GoogleRpcStatus {
  code?: number;
  details?: Array<ProtobufAny>;
}
`,
        );
        write(
          'frontend/server/src/generated/apisv2/auth/runtime.ts',
          `/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/auth.proto
 */

export const BASE_PATH = 'http://localhost';
`,
        );
        write(
          'frontend/server/src/generated/apisv2/auth/models/ProtobufAny.ts',
          `/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/auth.proto
 */

import { mapValues } from '../runtime.js';

export interface ProtobufAny {
  type?: string;
}
`,
        );
        write(
          'frontend/server/src/generated/apisv2/auth/models/GoogleRpcStatus.ts',
          `/* tslint:disable */
/* eslint-disable */
/**
 * backend/api/v2/auth.proto
 */

import { mapValues } from '../runtime.js';
import type { ProtobufAny } from './ProtobufAny.js';

export interface GoogleRpcStatus {
  code?: number;
  details?: Array<ProtobufAny>;
}
`,
        );

        dedupeGeneratedOpenApiSupportFiles(tempRepoRoot, 'v2:run');
        dedupeGeneratedOpenApiSupportFiles(tempRepoRoot, 'v2:auth');

        expect(
          fs.readFileSync(path.join(tempRepoRoot, 'frontend/src/apisv2/run/runtime.ts'), 'utf8'),
        ).toContain("export * from '../../generated/openapi/runtime';");
        expect(
          fs.readFileSync(
            path.join(tempRepoRoot, 'frontend/src/apisv2/run/models/ProtobufAny.ts'),
            'utf8',
          ),
        ).toContain("export * from '../../../generated/openapi/models/ProtobufAny';");
        expect(
          fs.readFileSync(
            path.join(tempRepoRoot, 'frontend/server/src/generated/apisv2/auth/runtime.ts'),
            'utf8',
          ),
        ).toContain("export * from '../../openapi/runtime.js';");
        expect(
          fs.readFileSync(
            path.join(
              tempRepoRoot,
              'frontend/server/src/generated/apisv2/auth/models/GoogleRpcStatus.ts',
            ),
            'utf8',
          ),
        ).toContain("export * from '../../../openapi/models/GoogleRpcStatus.js';");

        const clientSharedRuntime = fs.readFileSync(
          path.join(tempRepoRoot, 'frontend/src/generated/openapi/runtime.ts'),
          'utf8',
        );
        expect(clientSharedRuntime).toContain("export const BASE_PATH = 'http://localhost';");
        expect(clientSharedRuntime).not.toContain('backend/api/v2/run.proto');
        expect(clientSharedRuntime).not.toContain('/**');

        const serverSharedStatus = fs.readFileSync(
          path.join(tempRepoRoot, 'frontend/server/src/generated/openapi/models/GoogleRpcStatus.ts'),
          'utf8',
        );
        expect(serverSharedStatus).toContain("import type { ProtobufAny } from './ProtobufAny.js';");
        expect(serverSharedStatus).not.toContain('backend/api/v2/auth.proto');
      } finally {
        fs.rmSync(tempRepoRoot, { recursive: true, force: true });
      }
    });

    it('fails when a later target normalizes to different shared support content', () => {
      const tempRepoRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'openapi-dedupe-mismatch-'));
      const write = (relativePath, source) => {
        const filePath = path.join(tempRepoRoot, relativePath);
        fs.mkdirSync(path.dirname(filePath), { recursive: true });
        fs.writeFileSync(filePath, source);
      };

      try {
        write(
          'frontend/src/apisv2/run/runtime.ts',
          `/* tslint:disable */
/* eslint-disable */
export const BASE_PATH = 'run';
`,
        );
        write(
          'frontend/src/apisv2/run/models/ProtobufAny.ts',
          `/* tslint:disable */
/* eslint-disable */
export interface ProtobufAny {
  type?: string;
}
`,
        );
        write(
          'frontend/src/apisv2/run/models/GoogleRpcStatus.ts',
          `/* tslint:disable */
/* eslint-disable */
export interface GoogleRpcStatus {
  code?: number;
}
`,
        );
        write(
          'frontend/src/apisv2/pipeline/runtime.ts',
          `/* tslint:disable */
/* eslint-disable */
export const BASE_PATH = 'pipeline';
`,
        );
        write(
          'frontend/src/apisv2/pipeline/models/ProtobufAny.ts',
          `/* tslint:disable */
/* eslint-disable */
export interface ProtobufAny {
  type?: string;
}
`,
        );
        write(
          'frontend/src/apisv2/pipeline/models/GoogleRpcStatus.ts',
          `/* tslint:disable */
/* eslint-disable */
export interface GoogleRpcStatus {
  code?: number;
}
`,
        );

        dedupeGeneratedOpenApiSupportFiles(tempRepoRoot, 'v2:run');

        expect(() => dedupeGeneratedOpenApiSupportFiles(tempRepoRoot, 'v2:pipeline')).toThrow(
          'Shared OpenAPI support mismatch for runtime.ts.',
        );
        expect(
          fs.readFileSync(path.join(tempRepoRoot, 'frontend/src/generated/openapi/runtime.ts'), 'utf8'),
        ).toContain("export const BASE_PATH = 'run';");
        expect(
          fs.readFileSync(path.join(tempRepoRoot, 'frontend/src/apisv2/pipeline/runtime.ts'), 'utf8'),
        ).toContain("export const BASE_PATH = 'pipeline';");
      } finally {
        fs.rmSync(tempRepoRoot, { recursive: true, force: true });
      }
    });
  });
});

it('only generates native API clients', () => {
  const targets = resolveTargets(['all']);
  expect(targets.length).toBeGreaterThan(0);
  expect(targets.every(target => target.startsWith('v2:'))).toBe(true);
  expect(resolveTargets(['run'])).toEqual(['v2:run']);
});
