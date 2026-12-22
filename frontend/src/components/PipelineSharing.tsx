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
import { Autocomplete, Chip, TextField, Tooltip } from '@mui/material';
import { V2Pipeline } from 'src/apisv2/pipeline';
import { CustomRendererProps } from 'src/components/CustomTable';
import { NameWithTooltip } from 'src/components/CustomTableNameColumn';

// Keep these in line with NormalizeSharedNamespaces in
// backend/src/apiserver/model/pipeline_sharing.go (DNS-1123 labels, at most 20, never the owner).
export const MAX_SHARED_NAMESPACES = 20;
export const MAX_NAMESPACE_NAME_LENGTH = 63;
const NAMESPACE_NAME_REGEX = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;

/**
 * How the viewer relates to a pipeline. Sharing only applies to namespaced pipelines in
 * multi-user mode; until the viewer's namespace is known, nobody is treated as the owner.
 */
export type PipelineAccess = 'not-applicable' | 'unresolved' | 'owner' | 'consumer';

export function getPipelineAccess(
  pipeline: Pick<V2Pipeline, 'namespace'> | null | undefined,
  currentNamespace: string | undefined,
  multiUser: boolean | undefined,
): PipelineAccess {
  if (!multiUser || !pipeline?.namespace) return 'not-applicable';
  if (!currentNamespace) return 'unresolved';
  return pipeline.namespace === currentNamespace ? 'owner' : 'consumer';
}

/**
 * Returns the owner namespace when the pipeline belongs to a namespace other than the one the
 * viewer is working in, which means it was shared into the viewer's namespace. Callers outside
 * the namespaced (multi-user) views must not pass a namespace.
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
    return `"${invalid}" is not a valid namespace name. Use at most ${MAX_NAMESPACE_NAME_LENGTH} lowercase letters, digits and hyphens, starting and ending with a letter or digit.`;
  }
  if (ownerNamespace && namespaces.includes(ownerNamespace)) {
    return `"${ownerNamespace}" owns this pipeline already; remove it from the shared namespaces.`;
  }
  return undefined;
}

const SEPARATORS = /[\s,]+/;

function normalizeNamespaces(values: string[]): string[] {
  const names = values.flatMap((value) => value.split(SEPARATORS)).filter((name) => name !== '');
  return Array.from(new Set(names));
}

export const SharedFromChip: React.FC<{ namespace: string }> = ({ namespace }) => {
  const label = `Shared from ${namespace}`;
  // Namespaces can be 63 characters long; cap the chip and expose the full text.
  return (
    <Tooltip title={label} enterDelay={300}>
      <Chip
        size='small'
        variant='outlined'
        color='primary'
        label={label}
        aria-label={label}
        data-testid='shared-from-indicator'
        style={{ marginLeft: 8, flexShrink: 0, maxWidth: 'min(220px, 50%)' }}
      />
    </Tooltip>
  );
};

/** Keeps the owner chip visible in narrow table cells by truncating the name instead. */
export const NameWithSharedFrom: React.FC<{
  sharedFrom: string | undefined;
  children: React.ReactNode;
}> = ({ sharedFrom, children }) =>
  sharedFrom ? (
    <span style={{ display: 'flex', alignItems: 'center', minWidth: 0 }}>
      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', minWidth: 48 }}>{children}</span>
      <SharedFromChip namespace={sharedFrom} />
    </span>
  ) : (
    <>{children}</>
  );

export type PipelineNameValue = { display_name?: string; name?: string; sharedFrom?: string };

/** Table name cell that tags pipelines shared into the viewer's namespace with their owner. */
export const PipelineNameWithOwner: React.FC<CustomRendererProps<PipelineNameValue>> = (props) => (
  <NameWithSharedFrom sharedFrom={props.value?.sharedFrom}>
    <NameWithTooltip {...props} />
  </NameWithSharedFrom>
);

interface SharedNamespacesInputProps {
  id: string;
  namespaces: string[];
  onChange: (namespaces: string[]) => void;
  ownerNamespace: string | undefined;
  disabled?: boolean;
}

export const SHARED_NAMESPACES_HELP = `Consumer namespaces can view and run this pipeline; only the owner namespace can upload versions, delete it or change sharing. Press Enter, comma or space to add a name, or leave the field (up to ${MAX_SHARED_NAMESPACES}, each at most ${MAX_NAMESPACE_NAME_LENGTH} characters).`;

/**
 * Free-text chip input: consumer namespaces may not be listable by the publisher, so there are no
 * suggestions. Enter, comma, space or leaving the field commits the typed name.
 */
export const SharedNamespacesInput: React.FC<SharedNamespacesInputProps> = ({
  id,
  namespaces,
  onChange,
  ownerNamespace,
  disabled,
}) => {
  const [inputValue, setInputValue] = React.useState('');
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
      inputValue={inputValue}
      onInputChange={(_, value, reason) => {
        if (reason === 'input' && SEPARATORS.test(value)) {
          const parts = value.split(SEPARATORS);
          const pending = parts.pop() ?? '';
          onChange(normalizeNamespaces([...namespaces, ...parts]));
          setInputValue(pending);
          return;
        }
        setInputValue(value);
      }}
      onChange={(_, values) => onChange(normalizeNamespaces(values))}
      style={{ maxWidth: 600 }}
      renderInput={(params) => (
        <TextField
          {...params}
          variant='outlined'
          label='Share with namespaces (optional)'
          placeholder={namespaces.length ? '' : 'e.g. team-analytics'}
          error={!!error}
          helperText={error || SHARED_NAMESPACES_HELP}
        />
      )}
    />
  );
};
