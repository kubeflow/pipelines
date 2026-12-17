// Copyright 2018-2020 The Kubeflow Authors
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
import { constants as fsConstants, promises as fsPromises, readFileSync } from 'fs';
import type { Dirent } from 'fs';
import type { FileHandle } from 'fs/promises';
import { Transform, TransformOptions } from 'stream';
import { posix as path } from 'path';

/** get the server address from host, port, and schema (defaults to 'http'). */
export function getAddress({
  host,
  port,
  namespace,
  schema,
}: {
  host: string;
  port?: string | number;
  namespace?: string;
  schema?: string;
}) {
  namespace = namespace ? `.${namespace}` : '';
  port = port ? `:${port}` : '';
  return `${schema}://${host}${namespace}${port}`;
}

export function equalArrays(a1: any[], a2: any[]): boolean {
  if (!Array.isArray(a1) || !Array.isArray(a2) || a1.length !== a2.length) {
    return false;
  }
  return JSON.stringify(a1) === JSON.stringify(a2);
}

export function generateRandomString(length: number): string {
  let d = new Date().getTime();
  function randomChar(): string {
    const r = Math.trunc((d + Math.random() * 16) % 16);
    d = Math.floor(d / 16);
    return r.toString(16);
  }
  let str = '';
  for (let i = 0; i < length; ++i) {
    str += randomChar();
  }
  return str;
}

export function loadJSON<T>(filepath?: string, defaultValue?: T): T | undefined {
  if (!filepath) {
    return defaultValue;
  }
  try {
    return JSON.parse(readFileSync(filepath, 'utf-8'));
  } catch (error) {
    console.error(`Failed reading json data from '${filepath}':`);
    console.error(error);
    return defaultValue;
  }
}

export function parseJSONString<T>(str: string) {
  try {
    const jsonValue: T = JSON.parse(str);
    return jsonValue;
  } catch (e) {
    return undefined;
  }
}

/**
 * find final file path in pod:
 * 1. check volume and volume mount exist in pod
 * 2. if volume mount configured with subPath, check filePathInVolume startsWith subPath and prune filePathInVolume
 * 3. concat volume mount path with pruned filePathInVolume as final path or error message if check failed
 * @param pod contains volumes and volume mounts info
 * @param options
 *  - containerNames optional, will match to find container or container[0] in pod will be used
 *  - volumeMountName container volume mount name
 *  - filePathInVolume file path in volume
 * @return [final file path, error message if check failed, normalized volume mount root]
 */
export function findFileOnPodVolume(
  pod: any,
  options: {
    containerNames: string[] | undefined;
    volumeMountName: string;
    filePathInVolume: string;
  },
): [string, string | undefined, string?] {
  const { containerNames, volumeMountName, filePathInVolume } = options;

  const volumes = pod?.spec?.volumes;
  const prefixErrorMessage = `Cannot find file "volume://${volumeMountName}/${filePathInVolume}" in pod "${
    pod?.metadata?.name || 'unknown'
  }":`;
  // volumes not specified or volume named ${volumeMountName} not specified
  if (!Array.isArray(volumes) || !volumes.find((v) => v?.name === volumeMountName)) {
    return ['', `${prefixErrorMessage} volume "${volumeMountName}" not configured`];
  }

  // get pod main container
  let container;
  if (Array.isArray(pod.spec.containers)) {
    if (containerNames) {
      // find main container by container name match containerNames
      container = pod.spec.containers.find((c: { [name: string]: string }) =>
        containerNames.includes(c.name),
      );
    } else {
      // use containers[0] as pod main container
      container = pod.spec.containers[0];
    }
  }

  if (!container) {
    const containerNamesMessage = containerNames ? containerNames.join('" or "') : '';
    return ['', `${prefixErrorMessage} container "${containerNamesMessage}" not found`];
  }

  const volumeMounts = container.volumeMounts;
  if (!Array.isArray(volumeMounts)) {
    return ['', `${prefixErrorMessage} volume "${volumeMountName}" not mounted`];
  }

  // find volumes mount
  const volumeMount = volumeMounts.find((v) => {
    // volume name must be same
    if (v?.name !== volumeMountName) {
      return false;
    }
    // if volume subPath set, volume subPath must be prefix of key
    if (v?.subPath) {
      return isVolumePathInsideSubPath(filePathInVolume, v.subPath);
    }
    return true;
  });

  if (!volumeMount) {
    return [
      '',
      `${prefixErrorMessage} volume "${volumeMountName}" not mounted or volume "${volumeMountName}" with subPath (which is prefix of ${filePathInVolume}) not mounted`,
    ];
  }

  // resolve file path
  const [filePath, err] = resolveFilePathOnVolume({
    filePathInVolume,
    volumeMountPath: volumeMount.mountPath,
    volumeMountSubPath: volumeMount.subPath,
  });

  if (err) {
    return ['', `${prefixErrorMessage} ${err}`];
  }
  return [filePath, undefined, path.normalize(volumeMount.mountPath)];
}

export function resolveFilePathOnVolume(volume: {
  filePathInVolume: string;
  volumeMountPath: string;
  volumeMountSubPath: string | undefined;
}): [string, string | undefined] {
  const { filePathInVolume, volumeMountPath, volumeMountSubPath } = volume;
  const [safeFilePathInVolume, filePathErr] = normalizeRelativeVolumePath(
    filePathInVolume,
    'file path',
  );
  if (filePathErr) {
    return ['', filePathErr];
  }
  const safeVolumeMountPath = path.normalize(volumeMountPath);
  if (!path.isAbsolute(safeVolumeMountPath)) {
    return ['', `Volume mount path ${volumeMountPath} must be absolute`];
  }
  if (!volumeMountSubPath) {
    return [path.join(safeVolumeMountPath, safeFilePathInVolume), undefined];
  }
  const [safeVolumeMountSubPath, subPathErr] = normalizeRelativeVolumePath(
    volumeMountSubPath,
    'volume mount subpath',
  );
  if (subPathErr) {
    return ['', subPathErr];
  }
  if (
    safeFilePathInVolume === safeVolumeMountSubPath ||
    safeFilePathInVolume.startsWith(`${safeVolumeMountSubPath}/`)
  ) {
    const relativePath =
      safeFilePathInVolume === safeVolumeMountSubPath
        ? ''
        : safeFilePathInVolume.substring(safeVolumeMountSubPath.length + 1);
    return [path.join(safeVolumeMountPath, relativePath), undefined];
  }
  return [
    '',
    `File ${filePathInVolume} not mounted, expecting the file to be inside volume mount subpath ${volumeMountSubPath}`,
  ];
}

export interface OpenFileWithinRootError {
  message: string;
  pathEscaped: boolean;
}

export async function openFileWithinRoot(
  filePath: string,
  rootPath: string,
): Promise<[FileHandle | undefined, OpenFileWithinRootError | undefined]> {
  let fileHandle: FileHandle | undefined;
  try {
    const [realFilePath, realRootPath] = await Promise.all([
      fsPromises.realpath(filePath),
      fsPromises.realpath(rootPath),
    ]);
    if (!isPathWithinRoot(realFilePath, realRootPath)) {
      return [
        undefined,
        {
          message: `File ${filePath} resolves outside volume mount ${rootPath}`,
          pathEscaped: true,
        },
      ];
    }

    fileHandle = await fsPromises.open(
      realFilePath,
      // O_NONBLOCK returns at once from a named pipe, which would otherwise be
      // waited on until something opens it for writing.
      fsConstants.O_RDONLY | fsConstants.O_NOFOLLOW | fsConstants.O_NONBLOCK,
    );
    const openedFilePath = await resolveOpenedFilePath(fileHandle, realFilePath, filePath);
    if (!isPathWithinRoot(openedFilePath, realRootPath)) {
      await fileHandle.close();
      return [
        undefined,
        {
          message: `Opened file ${filePath} resolves outside volume mount ${rootPath}`,
          pathEscaped: true,
        },
      ];
    }
    return [fileHandle, undefined];
  } catch (error) {
    await fileHandle?.close().catch(() => undefined);
    return [
      undefined,
      {
        message: `Failed to open file ${filePath} inside volume mount ${rootPath}: ${error}`,
        pathEscaped: false,
      },
    ];
  }
}

async function resolveOpenedFilePath(
  fileHandle: FileHandle,
  realFilePath: string,
  requestedFilePath: string,
): Promise<string> {
  if (process.platform === 'linux') {
    // Validate the descriptor itself so a mutable path cannot be swapped between
    // open(), realpath(), and stat(). KFP's frontend server is deployed on Linux.
    return fsPromises.readlink(`/proc/self/fd/${fileHandle.fd}`);
  }

  // Keep local development on non-Linux hosts working where /proc is unavailable.
  const [openedFileStat, currentRealFilePath] = await Promise.all([
    fileHandle.stat(),
    fsPromises.realpath(realFilePath),
  ]);
  const currentFileStat = await fsPromises.stat(currentRealFilePath);
  if (openedFileStat.dev !== currentFileStat.dev || openedFileStat.ino !== currentFileStat.ino) {
    throw new Error(`File ${requestedFilePath} changed while it was being opened`);
  }
  return currentRealFilePath;
}

/**
 * Returns a path that names the directory an open handle refers to.
 *
 * Node.js reads a directory by path only. Reading the path that a handle was
 * opened from resolves that path a second time, and whoever can write under it
 * can make it lead somewhere else in between. The paths returned here name the
 * open directory itself, so they lead to it whatever its original path has
 * become: Linux resolves /proc/self/fd/<fd> to the open file, and macOS
 * resolves /.vol/<device>/<inode> to the inode, which cannot be reused while
 * the handle is open.
 */
async function getPathOfOpenDirectory(directory: FileHandle): Promise<string> {
  const opened = await directory.stat({ bigint: true });
  if (!opened.isDirectory()) {
    throw new Error('The open handle does not refer to a directory');
  }
  let directoryPath: string;
  if (process.platform === 'linux') {
    directoryPath = `/proc/self/fd/${directory.fd}`;
  } else if (process.platform === 'darwin') {
    directoryPath = `/.vol/${opened.dev}/${opened.ino}`;
  } else {
    throw new Error(`Cannot read a directory through its open handle on ${process.platform}`);
  }
  // Refuse rather than read something else where the path does not resolve as
  // expected, such as a filesystem that macOS cannot address by inode.
  const named = await fsPromises.stat(directoryPath, { bigint: true });
  if (named.dev !== opened.dev || named.ino !== opened.ino) {
    throw new Error(`${directoryPath} does not lead to the open directory`);
  }
  return directoryPath;
}

/**
 * Lists the directory that an open handle refers to. Use it for a handle that
 * passed a containment check, instead of listing the path it was opened from.
 *
 * Names are the bytes that the filesystem holds. A name need not be UTF-8, and
 * one that is not no longer names its entry once it has been decoded.
 */
export async function readDirectoryOfHandle(directory: FileHandle): Promise<Dirent<Buffer>[]> {
  return fsPromises.readdir(await getPathOfOpenDirectory(directory), {
    encoding: 'buffer',
    withFileTypes: true,
  });
}

/**
 * Opens an entry of the directory that an open handle refers to. The entry is
 * looked up in that directory, wherever the directory's path leads now, and a
 * symbolic link is refused rather than followed.
 */
export async function openEntryOfDirectoryHandle(
  directory: FileHandle,
  name: string,
): Promise<FileHandle> {
  if (!name || name === '.' || name === '..' || name.includes('/') || name.includes('\0')) {
    throw new Error(`${JSON.stringify(name)} is not the name of a directory entry`);
  }
  return fsPromises.open(
    `${await getPathOfOpenDirectory(directory)}/${name}`,
    // O_NONBLOCK returns at once from an entry that has become a named pipe.
    fsConstants.O_RDONLY | fsConstants.O_NOFOLLOW | fsConstants.O_NONBLOCK,
  );
}

function isPathWithinRoot(filePath: string, rootPath: string): boolean {
  const relativeFilePath = path.relative(rootPath, filePath);
  return (
    relativeFilePath !== '..' &&
    !relativeFilePath.startsWith('../') &&
    !path.isAbsolute(relativeFilePath)
  );
}

function normalizeRelativeVolumePath(
  filePath: string,
  pathLabel: string,
): [string, string | undefined] {
  if (filePath.includes('\0')) {
    return ['', `Invalid ${pathLabel} ${filePath}`];
  }
  if (!filePath) {
    return ['', undefined];
  }
  if (path.isAbsolute(filePath)) {
    return ['', `${pathLabel} ${filePath} must be relative`];
  }
  const segments = filePath.split('/');
  if (segments.some((segment) => segment === '..')) {
    return ['', `${pathLabel} ${filePath} must not contain parent directory segments`];
  }
  const normalized = path.normalize(filePath);
  if (normalized === '.' || normalized.startsWith('../') || normalized === '..') {
    return ['', `Invalid ${pathLabel} ${filePath}`];
  }
  return [normalized, undefined];
}

function isVolumePathInsideSubPath(filePathInVolume: string, volumeMountSubPath: string): boolean {
  const [safeFilePathInVolume, filePathErr] = normalizeRelativeVolumePath(
    filePathInVolume,
    'file path',
  );
  const [safeVolumeMountSubPath, subPathErr] = normalizeRelativeVolumePath(
    volumeMountSubPath,
    'volume mount subpath',
  );
  if (filePathErr || subPathErr) {
    return false;
  }
  return (
    safeFilePathInVolume === safeVolumeMountSubPath ||
    safeFilePathInVolume.startsWith(`${safeVolumeMountSubPath}/`)
  );
}

export interface PreviewStreamOptions extends TransformOptions {
  peek: number;
}

/**
 * Transform stream that only stream the first X number of bytes.
 */
export class PreviewStream extends Transform {
  constructor({ peek, ...opts }: PreviewStreamOptions) {
    // acts like passthrough
    let transform: TransformOptions['transform'] = (chunk, _encoding, callback) =>
      callback(undefined, chunk);
    // implements preview - peek must be positive number
    if (peek && peek > 0) {
      let size = 0;
      transform = (chunk, _encoding, callback) => {
        const delta = peek - size;
        size += chunk.length;
        if (size >= peek) {
          callback(undefined, chunk.slice(0, delta));
          this.resume(); // do not handle any subsequent data
          return;
        }
        callback(undefined, chunk);
      };
    }
    super({ ...opts, transform });
  }
}

export interface ErrorDetails {
  message: string;
  additionalInfo: any;
}
const UNKOWN_ERROR = 'Unknown error';
export async function parseError(error: any): Promise<ErrorDetails> {
  return (
    parseK8sError(error) ||
    (await parseKfpApiError(error)) ||
    parseGenericError(error) || { message: UNKOWN_ERROR, additionalInfo: error }
  );
}

function parseGenericError(error: any): ErrorDetails | undefined {
  if (!error) {
    return undefined;
  } else if (typeof error === 'string') {
    return {
      message: error,
      additionalInfo: error,
    };
  } else if (error instanceof Error) {
    return { message: error.message, additionalInfo: error };
  } else if (error.message && typeof error.message === 'string') {
    return { message: error.message, additionalInfo: error };
  } else if (
    error.url &&
    typeof error.url === 'string' &&
    error.status &&
    typeof error.status === 'number' &&
    error.statusText &&
    typeof error.statusText === 'string'
  ) {
    const { url, status, statusText } = error;
    return {
      message: `Fetching ${url} failed with status code ${status} and message: ${statusText}`,
      additionalInfo: { url, status, statusText },
    };
  }
  // Cannot understand error type
  return undefined;
}
async function parseKfpApiError(error: any): Promise<ErrorDetails | undefined> {
  if (!error) {
    return undefined;
  }

  // Swagger client throws the fetch response directly (with json()).
  // OpenAPI client throws ResponseError with response at error.response.
  const response =
    error && typeof error.json === 'function'
      ? error
      : error.response && typeof error.response.json === 'function'
        ? error.response
        : undefined;

  if (!response) {
    return undefined;
  }

  const canClone = typeof response.clone === 'function';

  if (!canClone && typeof response.text === 'function') {
    try {
      // Without clone(), read the body once as text so we can recover both JSON
      // and plain-text error payloads from the same buffer.
      const text = await response.text();
      const parsed = parseJSONString<{ error?: string; details?: any }>(text);
      if (parsed && typeof parsed.error === 'string') {
        return { message: parsed.error, additionalInfo: parsed.details ?? parsed };
      }
      if (text) {
        return { message: text, additionalInfo: text };
      }
      return undefined;
    } catch (_err) {
      return undefined;
    }
  }

  try {
    const jsonSource = canClone ? response.clone() : response;
    const json = await jsonSource.json();
    const { error: message, details } = json;
    if (typeof message === 'string') {
      return {
        message,
        additionalInfo: details ?? json,
      };
    }
  } catch (_err) {
    // Fall through and try parsing response text.
  }

  try {
    const textSource = canClone ? response.clone() : response;
    const text = await textSource.text();
    const parsed = parseJSONString<{ error?: string; details?: any }>(text);
    if (parsed && typeof parsed.error === 'string') {
      return { message: parsed.error, additionalInfo: parsed.details ?? parsed };
    }
    if (text) {
      return { message: text, additionalInfo: text };
    }
  } catch (_err) {
    return undefined;
  }

  return undefined;
}
function parseK8sError(error: any): ErrorDetails | undefined {
  if (!error || !error.body || typeof error.body !== 'object') {
    return undefined;
  }

  if (typeof error.body.message !== 'string') {
    return undefined;
  }

  // Kubernetes client http error has body with all the info.
  // Example error.body
  // {
  //   kind: 'Status',
  //   apiVersion: 'v1',
  //   metadata: {},
  //   status: 'Failure',
  //   message: 'pods "test-pod" not found',
  //   reason: 'NotFound',
  //   details: { name: 'test-pod', kind: 'pods' },
  //   code: 404
  // }
  return {
    message: error.body.message,
    additionalInfo: error.body,
  };
}

export function isAllowedResourceName(name: unknown): name is string {
  return (
    typeof name === 'string' &&
    name.length > 0 &&
    name.length <= 63 &&
    /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(name)
  );
}
