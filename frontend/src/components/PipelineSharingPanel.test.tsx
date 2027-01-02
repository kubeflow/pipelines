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

import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import * as React from 'react';
import { vi } from 'vitest';
import { ResponseError, V2Pipeline } from 'src/apisv2/pipeline';
import { PipelineSharingPanel } from 'src/components/PipelineSharingPanel';
import { Apis } from 'src/lib/Apis';
import { CommonTestWrapper } from 'src/TestWrapper';

const ownerPipeline: V2Pipeline = {
  pipeline_id: 'pipeline-id',
  display_name: 'pipeline',
  namespace: 'owner-ns',
  sharing: { namespaces: ['team-a'] },
};

function Harness({
  initial,
  namespace,
  multiUser,
}: {
  initial: V2Pipeline;
  namespace: string | undefined;
  multiUser: boolean;
}) {
  const [pipeline, setPipeline] = React.useState(initial);
  return (
    <PipelineSharingPanel
      pipeline={pipeline}
      namespace={namespace}
      multiUser={multiUser}
      onPipelineUpdated={setPipeline}
    />
  );
}

function renderPanel(
  pipeline: V2Pipeline,
  options: { namespace?: string; multiUser?: boolean } = {},
) {
  const namespace = 'namespace' in options ? options.namespace : 'owner-ns';
  return render(
    <CommonTestWrapper>
      <Harness initial={pipeline} namespace={namespace} multiUser={options.multiUser ?? true} />
    </CommonTestWrapper>,
  );
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function openDialog(): Promise<HTMLElement> {
  await userEvent.click(screen.getByRole('button', { name: 'Manage sharing' }));
  return screen.getByLabelText(/Share with namespaces/);
}

describe('PipelineSharingPanel', () => {
  let updatePipelineSpy: ReturnType<
    typeof vi.spyOn<typeof Apis.pipelineServiceApiV2, 'updatePipeline'>
  >;

  beforeEach(() => {
    updatePipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'updatePipeline');
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows the grants the server stored, not the ones that were submitted', async () => {
    updatePipelineSpy.mockResolvedValue({
      ...ownerPipeline,
      sharing: { namespaces: ['team-a', 'team-b', 'team-c'] },
    });
    renderPanel(ownerPipeline);
    expect(screen.getByText('Shared with: team-a')).toBeInTheDocument();

    const input = await openDialog();
    await userEvent.type(input, 'team-c team-b{enter}');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByText('Shared with: team-a, team-b, team-c')).toBeInTheDocument();
    expect(updatePipelineSpy).toHaveBeenCalledWith('pipeline-id', {
      sharing: { namespaces: ['team-a', 'team-c', 'team-b'] },
    });
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('treats a successful response without sharing as no grants', async () => {
    updatePipelineSpy.mockResolvedValue({ ...ownerPipeline, sharing: undefined });
    renderPanel(ownerPipeline);

    await openDialog();
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByText('Not shared with other namespaces.')).toBeInTheDocument();
  });

  it('revokes every grant with a PATCH that carries an empty namespace list', async () => {
    updatePipelineSpy.mockRestore();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ ...ownerPipeline, sharing: undefined }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    renderPanel(ownerPipeline);

    const input = await openDialog();
    await userEvent.click(input);
    await userEvent.keyboard('{Backspace}');
    expect(screen.queryByRole('button', { name: 'team-a' })).toBeNull();
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByText('Not shared with other namespaces.')).toBeInTheDocument();
    const [url, init] = fetchSpy.mock.calls[0];
    expect(String(url)).toMatch(/\/apis\/v2\/pipelines\/pipeline-id$/);
    expect(init?.method).toBe('PATCH');
    expect(JSON.parse(String(init?.body))).toEqual({ sharing: { namespaces: [] } });
  });

  it.each(['Escape', 'backdrop'])(
    'ignores %s while saving and then shows the server reason',
    async (dismiss) => {
      const pending = deferred<V2Pipeline>();
      updatePipelineSpy.mockReturnValue(pending.promise);
      renderPanel(ownerPipeline);

      await openDialog();
      await userEvent.click(screen.getByRole('button', { name: 'Save' }));
      if (dismiss === 'Escape') {
        fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
      } else {
        // MUI checks that the press starts and ends outside the dialog paper.
        await userEvent.click(screen.getByRole('dialog').parentElement!);
      }
      expect(screen.getByRole('dialog')).toBeInTheDocument();
      expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled();

      await act(async () => {
        pending.reject(
          new ResponseError(
            new Response(
              JSON.stringify({
                message: 'sharing is not supported by the Kubernetes pipeline store',
              }),
              { status: 400 },
            ),
            'Response returned an error code',
          ),
        );
      });

      expect(await screen.findByRole('alert')).toHaveTextContent(
        'Failed to update sharing: sharing is not supported by the Kubernetes pipeline store',
      );
      expect(screen.getByRole('dialog')).toBeInTheDocument();
      expect(screen.getByText('Shared with: team-a')).toBeInTheDocument();

      await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    },
  );

  it('blocks saving more than the namespace limit', async () => {
    const namespaces = Array.from({ length: 21 }, (_, index) => `team-${index}`);
    renderPanel({ ...ownerPipeline, sharing: { namespaces } });

    await openDialog();

    expect(screen.getByText(/Share with at most 20 namespaces; remove 1/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
  });

  it('shows consumers the owner and no sharing controls', () => {
    renderPanel({ ...ownerPipeline, sharing: undefined }, { namespace: 'team-a' });

    expect(screen.getByTestId('pipeline-sharing-consumer')).toHaveTextContent(
      'Shared from owner-ns',
    );
    expect(screen.queryByRole('button', { name: 'Manage sharing' })).toBeNull();
  });

  it('shows no controls until the namespace is known', () => {
    renderPanel(ownerPipeline, { namespace: undefined });

    expect(screen.queryByTestId('pipeline-sharing-owner')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Manage sharing' })).toBeNull();
  });

  it('renders nothing in single user mode or for global pipelines', () => {
    renderPanel(ownerPipeline, { multiUser: false });
    renderPanel({ ...ownerPipeline, namespace: undefined });

    expect(screen.queryByTestId('pipeline-sharing-owner')).toBeNull();
    expect(screen.queryByTestId('pipeline-sharing-consumer')).toBeNull();
  });
});
