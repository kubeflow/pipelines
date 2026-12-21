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

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { vi } from 'vitest';
import { ResponseError, V2Pipeline } from 'src/apisv2/pipeline';
import { PipelineSharingPanel } from 'src/components/PipelineSharingPanel';
import { Apis } from 'src/lib/Apis';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { NamespaceContext } from 'src/lib/KubeflowClient';
import { CommonTestWrapper } from 'src/TestWrapper';

const ownerPipeline: V2Pipeline = {
  pipeline_id: 'pipeline-id',
  display_name: 'pipeline',
  namespace: 'owner-ns',
  sharing: { namespaces: ['team-a'] },
};

function renderPanel(
  pipeline: V2Pipeline,
  { namespace = 'owner-ns', multiUser = true, onPipelineUpdated = vi.fn() } = {},
) {
  render(
    <CommonTestWrapper>
      <BuildInfoContext.Provider value={{ apiServerMultiUser: multiUser }}>
        <NamespaceContext.Provider value={namespace}>
          <PipelineSharingPanel pipeline={pipeline} onPipelineUpdated={onPipelineUpdated} />
        </NamespaceContext.Provider>
      </BuildInfoContext.Provider>
    </CommonTestWrapper>,
  );
  return onPipelineUpdated;
}

describe('PipelineSharingPanel', () => {
  const updatePipelineSpy = vi.spyOn(Apis.pipelineServiceApiV2, 'updatePipeline');

  beforeEach(() => {
    updatePipelineSpy.mockReset();
  });

  it('shows the grants and lets the owner replace them', async () => {
    updatePipelineSpy.mockResolvedValue({ ...ownerPipeline, sharing: undefined });
    const onPipelineUpdated = renderPanel(ownerPipeline);
    expect(screen.getByText('Shared with: team-a')).toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: 'Manage sharing' }));
    await userEvent.type(screen.getByLabelText(/Share with namespaces/), 'team-b{enter}');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(onPipelineUpdated).toHaveBeenCalled());
    expect(updatePipelineSpy).toHaveBeenCalledWith('pipeline-id', {
      sharing: { namespaces: ['team-a', 'team-b'] },
    });
    expect(onPipelineUpdated).toHaveBeenCalledWith(
      expect.objectContaining({ sharing: { namespaces: ['team-a', 'team-b'] } }),
    );
  });

  it('sends an empty sharing wrapper to revoke every grant', async () => {
    updatePipelineSpy.mockResolvedValue({ ...ownerPipeline, sharing: undefined });
    const onPipelineUpdated = renderPanel(ownerPipeline);

    await userEvent.click(screen.getByRole('button', { name: 'Manage sharing' }));
    await userEvent.click(screen.getByTestId('CancelIcon'));
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(onPipelineUpdated).toHaveBeenCalled());
    expect(updatePipelineSpy).toHaveBeenCalledWith('pipeline-id', { sharing: { namespaces: [] } });
  });

  it('shows the server reason when an update is rejected', async () => {
    updatePipelineSpy.mockRejectedValue(
      new ResponseError(
        new Response(
          JSON.stringify({ message: 'sharing is not supported by the Kubernetes pipeline store' }),
          { status: 400 },
        ),
        'Response returned an error code',
      ),
    );
    const onPipelineUpdated = renderPanel(ownerPipeline);

    await userEvent.click(screen.getByRole('button', { name: 'Manage sharing' }));
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Failed to update sharing: sharing is not supported by the Kubernetes pipeline store',
    );
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(onPipelineUpdated).not.toHaveBeenCalled();
  });

  it('blocks saving more than the namespace limit', async () => {
    const namespaces = Array.from({ length: 21 }, (_, index) => `team-${index}`);
    renderPanel({ ...ownerPipeline, sharing: { namespaces } });

    await userEvent.click(screen.getByRole('button', { name: 'Manage sharing' }));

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

  it('renders nothing in single user mode or for global pipelines', () => {
    renderPanel(ownerPipeline, { multiUser: false });
    renderPanel({ ...ownerPipeline, namespace: undefined });

    expect(screen.queryByTestId('pipeline-sharing-owner')).toBeNull();
    expect(screen.queryByTestId('pipeline-sharing-consumer')).toBeNull();
  });
});
