// Copyright 2026 The Kubeflow Authors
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

/**
 * Independently applies the same admin S3/MinIO provider policy the Go
 * launcher applies in backend/src/v2/config/s3.go, so a bug in one
 * implementation cannot bypass the other. See kubeflow/pipelines#14046.
 *
 * The rule, mirrored exactly from the Go side:
 *   1. If the launcher's `kfp-launcher` ConfigMap has ANY `default`/
 *      `Overrides` configured for this provider, that admin configuration is
 *      always authoritative -- a client-supplied providerInfo query can never
 *      override it, regardless of what it asks for.
 *   2. Only when no admin configuration exists for this provider at all does
 *      a client-supplied providerInfo get honored, gated by
 *      `allowUnmanagedProviderQueries` (default true), and subject to the
 *      SSRF/TLS-downgrade guardrails below.
 */

import { S3ProviderInfo } from '../handlers/artifacts.js';

export interface S3Credentials {
  fromEnv?: boolean;
  secretRef?: {
    secretName: string;
    accessKeyKey: string;
    secretKeyKey: string;
  };
}

export interface S3ProviderDefault {
  endpoint: string;
  credentials: S3Credentials;
  region?: string;
  disableSSL?: boolean;
  forcePathStyle?: boolean;
  maxRetries?: number;
}

export interface S3Override {
  bucketName: string;
  keyPrefix: string;
  credentials: S3Credentials;
  endpoint?: string;
  region?: string;
  disableSSL?: boolean;
  forcePathStyle?: boolean;
  maxRetries?: number;
}

export interface S3ProviderConfig {
  default?: S3ProviderDefault;
  // Capitalized in Go (`json:"Overrides"`), normalized to lowercase `overrides`
  // by launcher-config.ts; accept both spellings.
  Overrides?: S3Override[];
  overrides?: S3Override[];
  allowUnmanagedProviderQueries?: boolean;
}

export interface BucketProviders {
  minio?: S3ProviderConfig;
  s3?: S3ProviderConfig;
}

export interface S3ProviderDecision {
  /** Whether this request may proceed at all. */
  allowed: boolean;
  /** Set when allowed is false: why the request was rejected. */
  rejectionReason?: string;
  /**
   * The provider info to actually use. Null means "no admin config and no
   * (or an ignored) client query -- fall back to environment credentials",
   * matching the Go SessionInfo{Provider, Params: {fromEnv: "true"}} case.
   */
  effectiveProviderInfo: S3ProviderInfo | null;
}

function prefixMatches(key: string, overridePrefix: string): boolean {
  const normalizedKey = key.replace(/^\/+|\/+$/g, '');
  const normalizedPrefix = overridePrefix.replace(/^\/+|\/+$/g, '');
  return (
    normalizedPrefix === '' ||
    normalizedKey === normalizedPrefix ||
    normalizedKey.startsWith(`${normalizedPrefix}/`)
  );
}

function getOverrideByPrefix(
  overrides: S3Override[] | undefined,
  bucketName: string,
  keyPrefix: string,
): S3Override | undefined {
  return overrides?.find(
    (o) => o.bucketName === bucketName && prefixMatches(keyPrefix, o.keyPrefix || ''),
  );
}

function providerInfoFromAdminConfig(
  provider: 's3' | 'minio',
  config: S3ProviderConfig,
  bucketName: string,
  keyPrefix: string,
): S3ProviderInfo {
  const base = config.default;
  const overrides = config.Overrides ?? config.overrides;
  const override = getOverrideByPrefix(overrides, bucketName, keyPrefix);

  const endpoint = override?.endpoint || base?.endpoint || '';
  const region = override?.region ?? base?.region;
  const disableSSL = override?.disableSSL ?? base?.disableSSL ?? false;
  const credentials = override?.credentials ?? base?.credentials;

  const params: S3ProviderInfo['Params'] = {
    fromEnv: String(credentials?.fromEnv ?? false),
    endpoint,
    region,
    disableSSL: String(disableSSL),
  };
  if (credentials && !credentials.fromEnv && credentials.secretRef) {
    params.secretName = credentials.secretRef.secretName;
    params.accessKeyKey = credentials.secretRef.accessKeyKey;
    params.secretKeyKey = credentials.secretRef.secretKeyKey;
  }
  return { Provider: provider, Params: params };
}

/**
 * Resolves the S3/MinIO provider decision for one artifact request. See the
 * module-level rule summary above; this is the frontend's independent
 * enforcement of the same rule the Go launcher applies.
 */
export function resolveS3ProviderInfo(
  providers: BucketProviders | null | undefined,
  provider: 's3' | 'minio',
  bucketName: string,
  keyPrefix: string,
  queryProviderInfo: S3ProviderInfo | null,
  isTrustedQuery = false,
): S3ProviderDecision {
  const config = provider === 's3' ? providers?.s3 : providers?.minio;
  const overrides = config?.Overrides ?? config?.overrides;

  if (config && (config.default != null || overrides != null)) {
    return {
      allowed: true,
      effectiveProviderInfo: providerInfoFromAdminConfig(provider, config, bucketName, keyPrefix),
    };
  }

  // No admin configuration exists for this provider at all: the
  // client-supplied query is all there is to go on.
  if (!queryProviderInfo) {
    return { allowed: true, effectiveProviderInfo: null };
  }

  if (!isTrustedQuery) {
    const allowUnmanaged = config?.allowUnmanagedProviderQueries ?? true;
    if (!allowUnmanaged) {
      return {
        allowed: false,
        rejectionReason: `artifact provider query for bucket "${bucketName}" rejected: no ${provider} provider configuration exists and allowUnmanagedProviderQueries is disabled`,
        effectiveProviderInfo: null,
      };
    }

    // Exempt the platform's own built-in MinIO fallback from SSRF guardrails
    // designed for untrusted external URIs.
    if (!isBuiltInMinioFallback(provider, queryProviderInfo)) {
      const guardrailError = validateUnmanagedProviderQuery(queryProviderInfo);
      if (guardrailError) {
        return {
          allowed: false,
          rejectionReason: `artifact provider query for bucket "${bucketName}" rejected: ${guardrailError}`,
          effectiveProviderInfo: null,
        };
      }
    }
  }

  return { allowed: true, effectiveProviderInfo: queryProviderInfo };
}

function isBuiltInMinioFallback(provider: 's3' | 'minio', providerInfo: S3ProviderInfo): boolean {
  return (
    provider === 'minio' &&
    providerInfo.Provider === 'minio' &&
    providerInfo.Params.fromEnv === 'false' &&
    providerInfo.Params.secretName === 'mlpipeline-minio-artifact' &&
    providerInfo.Params.accessKeyKey === 'accesskey' &&
    providerInfo.Params.secretKeyKey === 'secretkey'
  );
}

/**
 * SSRF/TLS-downgrade guardrails for the unmanaged-query path only -- there is
 * no admin override here to grant permission for disableSSL, and no
 * allowlist entry to trust an endpoint against. Mirrors
 * validateUnmanagedProviderQuery in backend/src/v2/config/s3.go, including
 * its scope: only a literal loopback/link-local/private IP address is
 * rejected. A hostname is deliberately not resolved via DNS -- see the Go
 * side's comment for why (no defense against DNS rebinding, adds a real
 * network call, false confidence).
 */
const GO_TRUE_VALUES = new Set(['1', 't', 'T', 'TRUE', 'true', 'True']);

function isGoTrue(value: string | undefined): boolean {
  return value !== undefined && GO_TRUE_VALUES.has(value);
}

function validateUnmanagedProviderQuery(providerInfo: S3ProviderInfo): string | null {
  if (isGoTrue(providerInfo.Params.disableSSL)) {
    return 'disableSSL is only permitted via an admin-configured provider override';
  }
  if (isGoTrue(providerInfo.Params.disable_https)) {
    return 'disable_https is only permitted via an admin-configured provider override';
  }

  const endpoint = providerInfo.Params.endpoint;
  if (!endpoint) {
    return null;
  }

  let host: string;
  try {
    host = new URL(endpoint.match(/^https?:\/\//i) ? endpoint : `http://${endpoint}`).hostname;
  } catch {
    // Unparseable endpoint: let the actual connection attempt fail on its
    // own rather than blocking here.
    return null;
  }

  if (isUnsafeHost(host)) {
    return `endpoint "${host}" resolves to a loopback/link-local/private address, which is not permitted`;
  }
  if (/^http:\/\//i.test(endpoint.trim())) {
    return 'plaintext http:// endpoint is only permitted via an admin-configured provider override';
  }
  return null;
}

function isUnsafeIPv4Octets(a: number, b: number): boolean {
  return (
    a === 127 || // loopback
    a === 0 || // unspecified/"this network"
    (a === 169 && b === 254) || // link-local
    a === 10 || // RFC1918
    (a === 172 && b >= 16 && b <= 31) || // RFC1918
    (a === 192 && b === 168) // RFC1918
  );
}

function isUnsafeHost(host: string): boolean {
  const bare = host.replace(/^\[|\]$/g, '').toLowerCase();

  if (isIPv4(bare)) {
    const [a, b] = bare.split('.').map(Number);
    return isUnsafeIPv4Octets(a, b);
  }

  if (isIPv6(bare)) {
    const groups = parseIPv6Groups(bare);
    if (!groups) {
      return false;
    }
    const isAllZeroPrefix =
      groups[0] === 0 && groups[1] === 0 && groups[2] === 0 && groups[3] === 0 && groups[4] === 0;
    if (
      isAllZeroPrefix &&
      groups[5] === 0 &&
      groups[6] === 0 &&
      (groups[7] === 0 || groups[7] === 1)
    ) {
      return true; // :: (unspecified) or ::1 (loopback)
    }
    if (isAllZeroPrefix && groups[5] === 0xffff) {
      // ::ffff:0:0/96 IPv4-mapped IPv6 address: apply the IPv4 rules.
      return isUnsafeIPv4Octets((groups[6] >> 8) & 0xff, groups[6] & 0xff);
    }
    if ((groups[0] & 0xffc0) === 0xfe80) {
      return true; // link-local fe80::/10
    }
    if ((groups[0] & 0xfe00) === 0xfc00) {
      return true; // unique local fc00::/7
    }
    return false;
  }

  // Not a literal IP: see the caveat above on why hostnames aren't resolved.
  return false;
}

function isIPv4(host: string): boolean {
  const parts = host.split('.');
  return parts.length === 4 && parts.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255);
}

function isIPv6(host: string): boolean {
  return host.includes(':');
}

function parseIPv6Groups(addr: string): number[] | null {
  const zoneIndex = addr.indexOf('%');
  const withoutZone = zoneIndex === -1 ? addr : addr.slice(0, zoneIndex);
  const doubleColonParts = withoutZone.split('::');
  if (doubleColonParts.length > 2) {
    return null;
  }

  const parseSide = (side: string, allowIPv4Tail: boolean): number[] | null => {
    if (!side) {
      return [];
    }
    const parts = side.split(':');
    const result: number[] = [];
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (allowIPv4Tail && i === parts.length - 1 && part.includes('.')) {
        if (!isIPv4(part)) {
          return null;
        }
        const [a, b, c, d] = part.split('.').map(Number);
        result.push((a << 8) | b, (c << 8) | d);
        continue;
      }
      if (!/^[0-9a-f]{1,4}$/i.test(part)) {
        return null;
      }
      result.push(Number.parseInt(part, 16));
    }
    return result;
  };

  const hasCompression = doubleColonParts.length === 2;
  const left = parseSide(doubleColonParts[0], !hasCompression);
  const right = hasCompression ? parseSide(doubleColonParts[1], true) : [];
  if (!left || !right) {
    return null;
  }
  if (hasCompression) {
    const missing = 8 - left.length - right.length;
    if (missing <= 0) {
      return null;
    }
    return [...left, ...Array<number>(missing).fill(0), ...right];
  }
  return left.length === 8 ? left : null;
}
