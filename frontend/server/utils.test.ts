// Copyright 2020 The Kubeflow Authors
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
import { PassThrough } from 'stream';
import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import {
  PreviewStream,
  findFileOnPodVolume,
  openEntryOfDirectoryHandle,
  openFileWithinRoot,
  parseError,
  readDirectoryOfHandle,
  resolveFilePathOnVolume,
} from './utils.js';

describe('utils', () => {
  describe('PreviewStream', () => {
    it('should stream first 5 bytes', async () => {
      const peek = 5;
      const input = 'some string that will be truncated.';
      const source = new PassThrough();
      const preview = new PreviewStream({ peek });
      await new Promise<void>((resolve) => {
        const dst = source.pipe(preview).on('end', resolve);
        source.end(input);
        dst.once('readable', () => expect(dst.read().toString()).toBe(input.slice(0, peek)));
      });
    });

    it('should stream everything if peek==0', async () => {
      const peek = 0;
      const input = 'some string that will be truncated.';
      const source = new PassThrough();
      const preview = new PreviewStream({ peek });
      await new Promise<void>((resolve) => {
        const dst = source.pipe(preview).on('end', resolve);
        source.end(input);
        dst.once('readable', () => expect(dst.read().toString()).toBe(input));
      });
    });
  });

  describe('findFileOnPodVolume', () => {
    const podTemplateSpec = {
      spec: {
        containers: [
          {
            volumeMounts: [
              {
                name: 'output',
                mountPath: '/main',
              },
              {
                name: 'artifact',
                subPath: 'pipeline1',
                mountPath: '/main1',
              },
              {
                name: 'artifact',
                subPath: 'pipeline2',
                mountPath: '/main2',
              },
            ],
            name: 'main',
          },
          {
            volumeMounts: [
              {
                name: 'output',
                mountPath: '/data',
              },
              {
                name: 'artifact',
                subPath: 'pipeline1',
                mountPath: '/data1',
              },
              {
                name: 'artifact',
                subPath: 'pipeline2',
                mountPath: '/data2',
              },
            ],
            name: 'ml-pipeline-ui',
          },
        ],
        volumes: [
          {
            name: 'output',
            hostPath: {
              path: '/data/output',
              type: 'Directory',
            },
          },
          {
            name: 'artifact',
            persistentVolumeClaim: {
              claimName: 'artifact_pvc',
            },
          },
        ],
      },
    };

    it('parse file path with containerNames', () => {
      const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
        containerNames: ['ml-pipeline-ui', 'ml-pipeline-ui-artifact'],
        volumeMountName: 'output',
        filePathInVolume: 'a/b/c',
      });
      expect(err).toEqual(undefined);
      expect(filePath).toEqual('/data/a/b/c');
    });

    it('parse file path with containerNames and subPath', () => {
      const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
        containerNames: ['ml-pipeline-ui', 'ml-pipeline-ui-artifact'],
        volumeMountName: 'artifact',
        filePathInVolume: 'pipeline1/a/b/c',
      });
      expect(err).toEqual(undefined);
      expect(filePath).toEqual('/data1/a/b/c');
    });

    it('parse file path without containerNames', () => {
      const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
        containerNames: undefined,
        volumeMountName: 'output',
        filePathInVolume: 'a/b/c',
      });
      expect(err).toEqual(undefined);
      expect(filePath).toEqual('/main/a/b/c');
    });

    it('parse file path error with not exist volume', () => {
      const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
        containerNames: undefined,
        volumeMountName: 'other',
        filePathInVolume: 'a/b/c',
      });
      expect(err).toEqual(
        'Cannot find file "volume://other/a/b/c" in pod "unknown": volume "other" not configured',
      );
      expect(filePath).toEqual('');
    });

    it('parse file path error with not exist container', () => {
      const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
        containerNames: ['other1', 'other2'],
        volumeMountName: 'output',
        filePathInVolume: 'a/b/c',
      });
      expect(err).toEqual(
        'Cannot find file "volume://output/a/b/c" in pod "unknown": container "other1" or "other2" not found',
      );
      expect(filePath).toEqual('');
    });

    it('parse file path error with volume not mount error', () => {
      const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
        containerNames: undefined,
        volumeMountName: 'artifact',
        filePathInVolume: 'a/b/c',
      });
      expect(err).toEqual(
        'Cannot find file "volume://artifact/a/b/c" in pod "unknown": volume "artifact" not mounted or volume "artifact" with subPath (which is prefix of a/b/c) not mounted',
      );
      expect(filePath).toEqual('');
    });
  });

  describe('resolveFilePathOnVolume', () => {
    it('undefined volumeMountSubPath', () => {
      const path = resolveFilePathOnVolume({
        filePathInVolume: 'a/b/c',
        volumeMountPath: '/data',
        volumeMountSubPath: undefined,
      });
      expect(path).toEqual(['/data/a/b/c', undefined]);
    });

    it('resolves the volume root without volumeMountSubPath', () => {
      const path = resolveFilePathOnVolume({
        filePathInVolume: '',
        volumeMountPath: '/data',
        volumeMountSubPath: undefined,
      });
      expect(path).toEqual(['/data', undefined]);
    });

    it('with volumeMountSubPath', () => {
      const path = resolveFilePathOnVolume({
        volumeMountPath: '/data',
        filePathInVolume: 'a/b/c',
        volumeMountSubPath: 'a',
      });
      expect(path).toEqual(['/data/b/c', undefined]);
    });

    it('with multiple layer volumeMountSubPath', () => {
      const path = resolveFilePathOnVolume({
        volumeMountPath: '/data',
        filePathInVolume: 'a/b/c',
        volumeMountSubPath: 'a/b',
      });
      expect(path).toEqual(['/data/c', undefined]);
    });

    it('with not exist volumeMountSubPath', () => {
      const path = resolveFilePathOnVolume({
        volumeMountPath: '/data',
        filePathInVolume: 'a/b/c',
        volumeMountSubPath: 'other',
      });
      expect(path).toEqual([
        '',
        'File a/b/c not mounted, expecting the file to be inside volume mount subpath other',
      ]);
    });

    it('rejects parent directory traversal', () => {
      const path = resolveFilePathOnVolume({
        filePathInVolume: '../secret',
        volumeMountPath: '/data',
        volumeMountSubPath: undefined,
      });
      expect(path).toEqual(['', 'file path ../secret must not contain parent directory segments']);
    });

    it('rejects absolute paths', () => {
      const path = resolveFilePathOnVolume({
        filePathInVolume: '/etc/passwd',
        volumeMountPath: '/data',
        volumeMountSubPath: undefined,
      });
      expect(path).toEqual(['', 'file path /etc/passwd must be relative']);
    });

    it('requires subPath to match a full path segment', () => {
      const path = resolveFilePathOnVolume({
        volumeMountPath: '/data',
        filePathInVolume: 'ab/c',
        volumeMountSubPath: 'a',
      });
      expect(path).toEqual([
        '',
        'File ab/c not mounted, expecting the file to be inside volume mount subpath a',
      ]);
    });
  });

  describe('openFileWithinRoot', () => {
    afterEach(() => {
      vi.restoreAllMocks();
    });

    function makeTempDirectory(): string {
      return fs.mkdtempSync(path.join(os.tmpdir(), 'kfp-volume-test-'));
    }

    it.each(['final', 'intermediate'])('rejects an outside %s symlink', async (symlinkKind) => {
      const rootPath = makeTempDirectory();
      const outsidePath = makeTempDirectory();
      const outsideFilePath = path.join(outsidePath, 'secret');
      fs.writeFileSync(outsideFilePath, 'outside secret');
      const requestedFilePath =
        symlinkKind === 'final'
          ? path.join(rootPath, 'leak')
          : path.join(rootPath, 'escape', 'secret');
      fs.symlinkSync(
        symlinkKind === 'final' ? outsideFilePath : outsidePath,
        symlinkKind === 'final' ? requestedFilePath : path.join(rootPath, 'escape'),
      );

      try {
        const [fileHandle, error] = await openFileWithinRoot(requestedFilePath, rootPath);
        expect(fileHandle).toBeUndefined();
        expect(error).toMatchObject({ pathEscaped: true });
      } finally {
        fs.rmSync(rootPath, { recursive: true, force: true });
        fs.rmSync(outsidePath, { recursive: true, force: true });
      }
    });

    it('opens an in-root symlink through the validated file handle', async () => {
      const rootPath = makeTempDirectory();
      const targetPath = path.join(rootPath, 'content');
      const linkPath = path.join(rootPath, 'link');
      fs.writeFileSync(targetPath, 'inside content');
      fs.symlinkSync(targetPath, linkPath);

      try {
        const [fileHandle, error] = await openFileWithinRoot(linkPath, rootPath);
        expect(error).toBeUndefined();
        expect(await fileHandle?.readFile({ encoding: 'utf8' })).toBe('inside content');
        await fileHandle?.close();
      } finally {
        fs.rmSync(rootPath, { recursive: true, force: true });
      }
    });

    it('rejects an opened descriptor outside the root even when the requested path is inside', async () => {
      const rootPath = makeTempDirectory();
      const outsidePath = makeTempDirectory();
      const requestedFilePath = path.join(rootPath, 'artifact');
      const outsideFilePath = path.join(outsidePath, 'secret');
      fs.writeFileSync(requestedFilePath, 'inside content');
      fs.writeFileSync(outsideFilePath, 'outside secret');

      const outsideFileHandle = await fs.promises.open(outsideFilePath, fs.constants.O_RDONLY);
      vi.spyOn(process, 'platform', 'get').mockReturnValue('linux');
      vi.spyOn(fs.promises, 'open').mockResolvedValueOnce(outsideFileHandle);
      vi.spyOn(fs.promises, 'readlink').mockResolvedValueOnce(outsideFilePath);

      try {
        const [fileHandle, error] = await openFileWithinRoot(requestedFilePath, rootPath);
        expect(fileHandle).toBeUndefined();
        expect(error).toMatchObject({ pathEscaped: true });
      } finally {
        await outsideFileHandle.close().catch(() => undefined);
        fs.rmSync(rootPath, { recursive: true, force: true });
        fs.rmSync(outsidePath, { recursive: true, force: true });
      }
    });
  });

  describe('readDirectoryOfHandle', () => {
    const scratch: string[] = [];

    function makeTempDirectory(): string {
      const directory = fs.realpathSync(
        fs.mkdtempSync(path.join(os.tmpdir(), 'kfp-listing-test-')),
      );
      scratch.push(directory);
      return directory;
    }

    afterEach(() => {
      vi.restoreAllMocks();
      for (const directory of scratch.splice(0)) {
        fs.rmSync(directory, { recursive: true, force: true });
      }
    });

    it('lists the open directory after its path is made to lead elsewhere', async () => {
      const rootPath = makeTempDirectory();
      const outsidePath = makeTempDirectory();
      fs.writeFileSync(path.join(outsidePath, 'outside-name'), 'outside secret');
      const directoryPath = path.join(rootPath, 'artifact');
      fs.mkdirSync(path.join(directoryPath, 'nested'), { recursive: true });
      fs.writeFileSync(path.join(directoryPath, 'data.csv'), 'a,b');

      const [directory, error] = await openFileWithinRoot(directoryPath, rootPath);
      expect(error).toBeUndefined();
      try {
        fs.renameSync(directoryPath, path.join(rootPath, 'moved'));
        fs.symlinkSync(outsidePath, directoryPath);
        expect(fs.readdirSync(directoryPath)).toEqual(['outside-name']);

        const entries = await readDirectoryOfHandle(directory!);
        expect(
          entries.map((entry) => (entry.isDirectory() ? `${entry.name}/` : entry.name)).sort(),
        ).toEqual(['data.csv', 'nested/']);
      } finally {
        await directory?.close();
      }
    });

    it('opens entries of the open directory, and no link among them', async () => {
      const rootPath = makeTempDirectory();
      const outsidePath = makeTempDirectory();
      fs.writeFileSync(path.join(outsidePath, 'data.csv'), 'outside secret');
      const directoryPath = path.join(rootPath, 'artifact');
      fs.mkdirSync(directoryPath);
      fs.writeFileSync(path.join(directoryPath, 'data.csv'), 'a,b');
      fs.symlinkSync(path.join(outsidePath, 'data.csv'), path.join(directoryPath, 'link'));

      const [directory, error] = await openFileWithinRoot(directoryPath, rootPath);
      expect(error).toBeUndefined();
      try {
        // The same name now leads to another file by path.
        fs.renameSync(directoryPath, path.join(rootPath, 'moved'));
        fs.symlinkSync(outsidePath, directoryPath);
        expect(fs.readFileSync(path.join(directoryPath, 'data.csv'), 'utf8')).toBe(
          'outside secret',
        );

        const entry = await openEntryOfDirectoryHandle(directory!, 'data.csv');
        try {
          expect(await entry.readFile({ encoding: 'utf8' })).toBe('a,b');
        } finally {
          await entry.close();
        }
        await expect(openEntryOfDirectoryHandle(directory!, 'link')).rejects.toMatchObject({
          code: 'ELOOP',
        });
        for (const name of ['', '.', '..', '../moved', 'nested/file']) {
          await expect(openEntryOfDirectoryHandle(directory!, name), name).rejects.toThrow(
            /not the name of a directory entry/,
          );
        }
      } finally {
        await directory?.close();
      }
    });

    it('refuses a handle that is not a directory', async () => {
      const rootPath = makeTempDirectory();
      fs.writeFileSync(path.join(rootPath, 'file'), 'content');
      const file = await fs.promises.open(path.join(rootPath, 'file'), fs.constants.O_RDONLY);
      try {
        await expect(readDirectoryOfHandle(file)).rejects.toThrow(/not refer to a directory/);
      } finally {
        await file.close();
      }
    });

    it('refuses to fall back to the path where it cannot name the open directory', async () => {
      const rootPath = makeTempDirectory();
      const directory = await fs.promises.open(rootPath, fs.constants.O_RDONLY);
      const readdir = vi.spyOn(fs.promises, 'readdir');
      vi.spyOn(process, 'platform', 'get').mockReturnValue('freebsd');
      try {
        await expect(readDirectoryOfHandle(directory)).rejects.toThrow(/on freebsd/);
        expect(readdir).not.toHaveBeenCalled();
      } finally {
        await directory.close();
      }
    });
  });

  describe('parseError', () => {
    it('parses nested non-cloneable KFP error responses from text without consuming the body twice', async () => {
      let consumed = false;
      const response = {
        async json() {
          consumed = true;
          throw new Error('json parse failed');
        },
        async text() {
          if (consumed) {
            throw new Error('body already consumed');
          }
          consumed = true;
          return JSON.stringify({ error: 'backend exploded', details: { status: 500 } });
        },
      };

      await expect(parseError({ response })).resolves.toEqual({
        message: 'backend exploded',
        additionalInfo: { status: 500 },
      });
    });

    it('returns plain text for direct non-cloneable KFP responses', async () => {
      let consumed = false;
      const response = {
        async json() {
          consumed = true;
          throw new Error('json parse failed');
        },
        async text() {
          if (consumed) {
            throw new Error('body already consumed');
          }
          consumed = true;
          return 'plain text failure';
        },
      };

      await expect(parseError(response)).resolves.toEqual({
        message: 'plain text failure',
        additionalInfo: 'plain text failure',
      });
    });
  });
});
