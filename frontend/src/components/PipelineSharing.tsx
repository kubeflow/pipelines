/*
 * Copyright 2026 The Kubeflow Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import * as React from 'react';
import { Autocomplete, Chip, TextField } from '@mui/material';
import { ResponseError, V2Pipeline } from 'src/apisv2/pipeline';
import { errorToMessage } from 'src/lib/Utils';

export const MAX_SHARED_NAMESPACES = 20;

const NAMESPACE_NAME_REGEX = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;
const MAX_NAMESPACE_NAME_LENGTH = 63;

/**
 * Returns the owner namespace when the pipeline belongs to a namespace other than the one the
 * viewer is working in, which means it was shared into the viewer's namespace.
 */
export function getSharedFromNamespace(
  pipeline: Pick<V2Pipeline, 'namespace'> | null | undefined,
  currentNamespace: string | undefined,
): string | undefined {
  const owner = pipeline?.namespace;
  return owner && currentNamespace && owner !== currentNamespace ? owner : undefined;
}

/** Mirrors the server-side checks so users can fix mistakes before submitting. */
export function validateSharedNamespaces(
  namespaces: string[],
  ownerNamespace: string | undefined,
): string | undefined {
  if (namespaces.length > MAX_SHARED_NAMESPACES) {
    return `Share with at most ${MAX_SHARED_NAMESPACES} namespaces; remove ${
      namespaces.length - MAX_SHARED_NAMESPACES
    }.`;
  }
  const invalid = namespaces.find(
    (name) => name.length > MAX_NAMESPACE_NAME_LENGTH || !NAMESPACE_NAME_REGEX.test(name),
  );
  if (invalid !== undefined) {
    return `"${invalid}" is not a valid namespace name. Use lowercase letters, digits and hyphens, starting and ending with a letter or digit.`;
  }
  if (ownerNamespace && namespaces.includes(ownerNamespace)) {
    return `"${ownerNamespace}" owns this pipeline already; remove it from the shared namespaces.`;
  }
  return undefined;
}

/**
 * The generated client throws ResponseError with a generic message; the API server's reason
 * (for example the sharing limit or a Kubernetes-store rejection) is in the response body.
 */
export async function sharingErrorToMessage(error: unknown): Promise<string> {
  if (!(error instanceof ResponseError)) {
    return (await errorToMessage(error)) || 'Unknown error.';
  }
  const text = await error.response
    .clone()
    .text()
    .catch(() => '');
  let message = text;
  try {
    const body = JSON.parse(text);
    message = body?.message || body?.error || text;
  } catch {
    // Not JSON: show the body as is.
  }
  return message || `Request failed with HTTP ${error.response.status}.`;
}

function normalizeNamespaces(values: string[]): string[] {
  const names = values.flatMap((value) => value.split(/[\s,]+/)).filter((name) => name !== '');
  return Array.from(new Set(names));
}

export const SharedFromChip: React.FC<{ namespace: string }> = ({ namespace }) => (
  <Chip
    size='small'
    variant='outlined'
    color='primary'
    label={`Shared from ${namespace}`}
    data-testid='shared-from-indicator'
    style={{ marginLeft: 8, flexShrink: 0 }}
  />
);

/** Keeps the owner chip visible in narrow table cells by truncating the name instead. */
export const NameWithSharedFrom: React.FC<{
  sharedFrom: string | undefined;
  children: React.ReactNode;
}> = ({ sharedFrom, children }) =>
  sharedFrom ? (
    <span style={{ display: 'flex', alignItems: 'center', minWidth: 0 }}>
      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>{children}</span>
      <SharedFromChip namespace={sharedFrom} />
    </span>
  ) : (
    <>{children}</>
  );

interface SharedNamespacesInputProps {
  id: string;
  namespaces: string[];
  onChange: (namespaces: string[]) => void;
  ownerNamespace: string | undefined;
  disabled?: boolean;
}

/**
 * Free-text chip input: consumer namespaces may not be listable by the publisher, so there are no
 * suggestions. Enter or blur commits the typed text; commas or spaces separate several names.
 */
export const SharedNamespacesInput: React.FC<SharedNamespacesInputProps> = ({
  id,
  namespaces,
  onChange,
  ownerNamespace,
  disabled,
}) => {
  const error = validateSharedNamespaces(namespaces, ownerNamespace);
  return (
    <Autocomplete<string, true, false, true>
      id={id}
      multiple={true}
      freeSolo={true}
      autoSelect={true}
      disabled={disabled}
      options={[]}
      value={namespaces}
      onChange={(_, values) => onChange(normalizeNamespaces(values))}
      style={{ maxWidth: 600 }}
      renderInput={(params) => (
        <TextField
          {...params}
          variant='outlined'
          label='Share with namespaces (optional)'
          placeholder={namespaces.length ? '' : 'e.g. team-analytics'}
          error={!!error}
          helperText={
            error ||
            'Consumer namespaces can view and run this pipeline. Only the owner namespace can upload versions, delete it or change sharing.'
          }
        />
      )}
    />
  );
};
