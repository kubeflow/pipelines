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

import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import * as React from 'react';
import { vi } from 'vitest';
import {
  getPipelineAccess,
  getSharedFromNamespace,
  SharedNamespacesInput,
  validateSharedNamespaces,
} from 'src/components/PipelineSharing';

describe('getSharedFromNamespace', () => {
  it('returns the owner only for pipelines from another namespace', () => {
    expect(getSharedFromNamespace({ namespace: 'owner' }, 'consumer')).toBe('owner');
    expect(getSharedFromNamespace({ namespace: 'owner' }, 'owner')).toBeUndefined();
    expect(getSharedFromNamespace({ namespace: '' }, 'consumer')).toBeUndefined();
    expect(getSharedFromNamespace({ namespace: 'owner' }, undefined)).toBeUndefined();
    expect(getSharedFromNamespace(null, 'consumer')).toBeUndefined();
  });
});

describe('getPipelineAccess', () => {
  it('requires multi-user mode, a namespaced pipeline and a positive namespace match', () => {
    expect(getPipelineAccess({ namespace: 'owner' }, 'other', false)).toBe('not-applicable');
    expect(getPipelineAccess({ namespace: 'owner' }, 'other', undefined)).toBe('not-applicable');
    expect(getPipelineAccess({}, 'owner', true)).toBe('not-applicable');
    expect(getPipelineAccess({ namespace: 'owner' }, undefined, true)).toBe('unresolved');
    expect(getPipelineAccess({ namespace: 'owner' }, 'owner', true)).toBe('owner');
    expect(getPipelineAccess({ namespace: 'owner' }, 'other', true)).toBe('consumer');
  });
});

describe('validateSharedNamespaces', () => {
  const names = (count: number) => Array.from({ length: count }, (_, index) => `ns-${index}`);

  it('accepts valid consumer namespaces up to the limits', () => {
    expect(validateSharedNamespaces(['team-a', 'b1'], 'owner')).toBeUndefined();
    expect(validateSharedNamespaces([], 'owner')).toBeUndefined();
    expect(validateSharedNamespaces(names(20), 'owner')).toBeUndefined();
    expect(validateSharedNamespaces(['a'.repeat(63)], 'owner')).toBeUndefined();
  });

  it('rejects 21 namespaces, 64-character names, invalid names and the owner', () => {
    expect(validateSharedNamespaces(names(21), 'owner')).toMatch(/at most 20 namespaces; remove 1/);
    expect(validateSharedNamespaces(['a'.repeat(64)], 'owner')).toMatch(/at most 63 lowercase/);
    expect(validateSharedNamespaces(['Team_A'], 'owner')).toMatch(/"Team_A" is not a valid/);
    expect(validateSharedNamespaces(['-team'], 'owner')).toMatch(/is not a valid/);
    expect(validateSharedNamespaces(['owner'], 'owner')).toMatch(/"owner" owns this pipeline/);
  });
});

describe('SharedNamespacesInput', () => {
  function Harness({ onChange }: { onChange: (namespaces: string[]) => void }) {
    const [namespaces, setNamespaces] = React.useState<string[]>([]);
    return (
      <SharedNamespacesInput
        id='test'
        namespaces={namespaces}
        onChange={(next) => {
          setNamespaces(next);
          onChange(next);
        }}
        ownerNamespace='owner'
      />
    );
  }

  it('adds names on comma, space, Enter and blur, without duplicates', async () => {
    const onChange = vi.fn();
    render(<Harness onChange={onChange} />);
    const input = screen.getByLabelText(/Share with namespaces/);

    await userEvent.type(input, 'team-a,team-b team-c{enter}team-a ');
    await userEvent.type(input, 'team-d');
    await userEvent.tab();

    expect(onChange).toHaveBeenLastCalledWith(['team-a', 'team-b', 'team-c', 'team-d']);
    expect(screen.getByText(/Press Enter, comma or space to add a name/)).toBeInTheDocument();
  });
});
