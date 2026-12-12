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

import { ThemeProvider } from 'src/components/shell/ThemeProvider';
import * as React from 'react';
import { act, render, renderHook, screen, waitFor } from '@testing-library/react';
import ExecutionNode, { useLifecycleTooltip } from './ExecutionNode';
import userEvent from '@testing-library/user-event';
import { vi } from 'vitest';
import { PipelineTaskTaskState } from 'src/apisv2/run';
import { ReactFlowProvider } from '@xyflow/react';

beforeEach(() => {
  vi.stubGlobal(
    'matchMedia',
    vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })),
  );
});
afterEach(() => vi.unstubAllGlobals());

describe('ExecutionNode', () => {
  const renderWithProvider = (component: React.ReactElement) => {
    return render(
      <ThemeProvider>
        <ReactFlowProvider>{component}</ReactFlowProvider>
      </ThemeProvider>,
    );
  };

  it('keeps the blue ring for selection without requiring focus', () => {
    const node = (selected: boolean) => (
      <ThemeProvider>
        <ReactFlowProvider>
          <ExecutionNode id='exec-1' data={{ label: 'train-step' }} selected={selected} />
        </ReactFlowProvider>
      </ThemeProvider>
    );
    const { rerender } = render(node(false));
    const button = screen.getByRole('button', { name: 'train-step' });
    expect(button).not.toHaveAttribute('data-selected');
    rerender(node(true));
    expect(button).not.toHaveFocus();
    expect(button).toHaveAttribute('data-selected', 'true');
    rerender(node(false));
    expect(button).not.toHaveAttribute('data-selected');
  });

  it('renders the execution label', () => {
    renderWithProvider(
      <ExecutionNode id='exec-1' data={{ label: 'train-step', state: undefined }} />,
    );
    expect(screen.getByText('train-step')).toBeInTheDocument();
    const reserved = screen
      .getByRole('button', { name: 'train-step' })
      .querySelector('.kfp-graph-node-status');
    expect(reserved).toBeEmptyDOMElement();
    expect(reserved).toHaveAttribute('aria-hidden', 'true');
  });

  it('renders with SUCCEEDED state and correct icon', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{ label: 'completed-step', state: PipelineTaskTaskState.SUCCEEDED }}
      />,
    );
    expect(screen.getByText('completed-step')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'completed-step' })).toHaveAccessibleDescription(
      'Succeeded',
    );
  });

  it('renders with RUNNING state and correct icon', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{ label: 'running-step', state: PipelineTaskTaskState.RUNNING }}
      />,
    );
    expect(screen.getByText('running-step')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'running-step' })).toHaveAccessibleDescription(
      'Running',
    );
  });

  it('renders with FAILED state and correct icon', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{ label: 'failed-step', state: PipelineTaskTaskState.FAILED }}
      />,
    );
    expect(screen.getByText('failed-step')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'failed-step' })).toHaveAccessibleDescription(
      'Failed',
    );
  });

  it('shows a warning icon instead of the running icon when a lifecycle message is present', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'stuck-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'ImagePullBackOff',
        }}
      />,
    );
    expect(document.querySelector('[data-state="WARNING"]')).toBeInTheDocument();
    expect(document.querySelector('[data-state="RUNNING"]')).not.toBeInTheDocument();
    expect(document.querySelector('[data-state="FAILED"]')).not.toBeInTheDocument();
  });

  it('announces the lifecycle status in the node name', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'stuck-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'ImagePullBackOff',
        }}
      />,
    );
    expect(
      screen.getByRole('button', { name: 'stuck-step, pod lifecycle warning' }),
    ).toBeInTheDocument();
  });

  it('shows the failed icon, not the warning, once the task has failed', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'oom-step',
          state: PipelineTaskTaskState.FAILED,
          lifecycleMessage: 'OOMKilled',
        }}
      />,
    );
    expect(document.querySelector('[data-state="FAILED"]')).toBeInTheDocument();
    expect(document.querySelector('[data-state="WARNING"]')).not.toBeInTheDocument();
  });

  it('shows an unclassified lifecycle message as a blue info status', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'odd-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'ContainerCreating',
          lifecycleCategory: 'unknown',
        }}
      />,
    );
    expect(document.querySelector('[data-state="INFO"]')!).toBeInTheDocument();
    expect(document.querySelector('[data-state="WARNING"]')).not.toBeInTheDocument();
    expect(
      screen.getByRole('button', { name: 'odd-step, pod lifecycle status' }),
    ).toBeInTheDocument();
  });

  it('keeps the amber warning for every classified category', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'sched-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'Insufficient cpu',
          lifecycleCategory: 'scheduling',
        }}
      />,
    );
    expect(document.querySelector('[data-state="WARNING"]')!).toBeInTheDocument();
    expect(document.querySelector('[data-state="INFO"]')).not.toBeInTheDocument();
  });

  it('shows the category and message in a tooltip on hover', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'stuck-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'Back-off pulling image "nope:latest"',
          lifecycleCategory: 'image-pull',
        }}
      />,
    );
    await userEvent.hover(document.querySelector('[data-state="WARNING"]')!);
    const tooltip = await screen.findByTestId('lifecycle-tooltip');
    expect(tooltip).toHaveTextContent('Image pull problem');
    expect(tooltip).toHaveTextContent('Back-off pulling image "nope:latest"');
  });

  it('shows the reason in a tooltip on a failed node too', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'oom-step',
          state: PipelineTaskTaskState.FAILED,
          lifecycleMessage: 'main: OOMKilled (exit code 137)',
          lifecycleCategory: 'runtime',
        }}
      />,
    );
    await userEvent.hover(document.querySelector('[data-state="FAILED"]')!);
    expect(await screen.findByTestId('lifecycle-tooltip')).toHaveTextContent('OOMKilled');
  });

  it('opens the tooltip when the node receives keyboard focus', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'stuck-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'Back-off pulling image "nope:latest"',
          lifecycleCategory: 'image-pull',
        }}
      />,
    );
    expect(screen.queryByTestId('lifecycle-tooltip')).not.toBeInTheDocument();
    await userEvent.tab();
    expect(screen.getByRole('button', { name: /stuck-step/ })).toHaveFocus();
    const tooltip = await screen.findByTestId('lifecycle-tooltip');
    expect(tooltip).toHaveTextContent('Image pull problem');
    expect(tooltip).toHaveTextContent('Back-off pulling image "nope:latest"');

    await userEvent.keyboard('{Escape}');
    await waitFor(() => expect(screen.queryByTestId('lifecycle-tooltip')).not.toBeInTheDocument());
  });

  it('opens the tooltip on keyboard focus of a failed node too', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'oom-step',
          state: PipelineTaskTaskState.FAILED,
          lifecycleMessage: 'main: OOMKilled (exit code 137)',
          lifecycleCategory: 'runtime',
        }}
      />,
    );
    await userEvent.tab();
    expect(await screen.findByTestId('lifecycle-tooltip')).toHaveTextContent('OOMKilled');
  });

  it('closes the keyboard tooltip when focus leaves the node', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'stuck-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'Insufficient cpu',
          lifecycleCategory: 'scheduling',
        }}
      />,
    );
    await userEvent.tab();
    await screen.findByTestId('lifecycle-tooltip');
    await userEvent.tab();
    await waitFor(() => expect(screen.queryByTestId('lifecycle-tooltip')).not.toBeInTheDocument());
  });

  it('associates the focused button with the tooltip content via aria-describedby', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'stuck-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'Back-off pulling image "nope:latest"',
          lifecycleCategory: 'image-pull',
        }}
      />,
    );
    const button = screen.getByRole('button', { name: /stuck-step/ });
    expect(button).toHaveAttribute('aria-describedby', 'exec-1-status');
    await userEvent.tab();
    expect(button).toHaveFocus();
    const tooltip = await screen.findByTestId('lifecycle-tooltip');
    const describedBy = button.getAttribute('aria-describedby');
    expect(describedBy).toBeTruthy();
    expect(describedBy?.split(' ')).toEqual(['exec-1-status', tooltip.id]);
    expect(tooltip).toHaveTextContent('Image pull problem');
    expect(tooltip).toHaveTextContent('Back-off pulling image "nope:latest"');
  });

  it('does not describe a focused node that has no lifecycle diagnostic', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{ label: 'healthy-step', state: PipelineTaskTaskState.RUNNING }}
      />,
    );
    await userEvent.tab();
    const button = screen.getByRole('button', { name: /healthy-step/ });
    expect(button).toHaveFocus();
    // There is no tooltip element for an id to point at, so the button must not claim one.
    expect(button).toHaveAccessibleDescription();
    expect(screen.queryByTestId('lifecycle-tooltip')).not.toBeInTheDocument();
  });

  it('does not describe a debug-paused node whose pause icon replaces the lifecycle icon', async () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'paused-step',
          state: PipelineTaskTaskState.RUNNING,
          debugPauseBarrier: 'before',
          lifecycleMessage: 'Insufficient cpu',
          lifecycleCategory: 'scheduling',
        }}
      />,
    );
    await userEvent.tab();
    // The node is not announced as having a lifecycle warning either: that icon is not rendered.
    const button = screen.getByRole('button', { name: /paused-step/ });
    expect(button).toHaveFocus();
    expect(button).not.toHaveAccessibleName(/lifecycle warning/);
    expect(button).toHaveAccessibleDescription();
    expect(screen.queryByTestId('lifecycle-tooltip')).not.toBeInTheDocument();
  });

  it('keeps a disabled tooltip closed and undescribed when focused', () => {
    const { result } = renderHook(() => useLifecycleTooltip(false));
    act(() => result.current.focusProps.onFocus());
    act(() => result.current.onOpen());
    expect(result.current.open).toBe(false);
    expect(result.current.focusProps['aria-describedby']).toBeUndefined();
  });

  it('keeps the tooltip open after a mouse leave while focus remains', () => {
    // onClose is MUI's mouse-leave callback; when the control is still focused the
    // tooltip must stay open. The hook owns that decision, so test it directly.
    const { result } = renderHook(() => useLifecycleTooltip());
    act(() => result.current.focusProps.onFocus());
    act(() => result.current.onOpen());
    expect(result.current.open).toBe(true);
    act(() => result.current.onClose());
    expect(result.current.open).toBe(true);
    act(() => result.current.focusProps.onBlur());
    expect(result.current.open).toBe(false);
  });

  it('dismisses the tooltip on Escape without waiting for blur', () => {
    const { result } = renderHook(() => useLifecycleTooltip());
    act(() => result.current.focusProps.onFocus());
    expect(result.current.open).toBe(true);
    act(() =>
      result.current.focusProps.onKeyDown({
        key: 'Escape',
      } as React.KeyboardEvent),
    );
    expect(result.current.open).toBe(false);
  });

  it('shows no warning when the lifecycle message is empty', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{ label: 'healthy-step', state: PipelineTaskTaskState.RUNNING, lifecycleMessage: '' }}
      />,
    );
    expect(document.querySelector('[data-state="RUNNING"]')).toBeInTheDocument();
    expect(document.querySelector('[data-state="WARNING"]')).not.toBeInTheDocument();
  });

  it('sets the title attribute', () => {
    renderWithProvider(
      <ExecutionNode id='exec-1' data={{ label: 'titled-step', state: undefined }} />,
    );
    expect(screen.getByTitle('titled-step')).toBeInTheDocument();
  });

  it('keeps the task name as a title on the label when there is a lifecycle message', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'long-named-step',
          state: PipelineTaskTaskState.RUNNING,
          lifecycleMessage: 'Unschedulable: 0/1 nodes are available',
          lifecycleCategory: 'scheduling',
        }}
      />,
    );
    expect(screen.getByTitle('long-named-step')).toHaveTextContent('long-named-step');
  });

  it('renders hidden, non-connectable edge anchors', () => {
    const { container } = renderWithProvider(
      <ExecutionNode id='exec-1' data={{ label: 'anchored-step', state: undefined }} />,
    );
    const handles = container.querySelectorAll('.react-flow__handle');

    expect(handles).toHaveLength(2);
    handles.forEach((handle) => {
      expect(handle).toHaveStyle({
        height: '1px',
        minHeight: '1px',
        minWidth: '1px',
        opacity: '0',
        pointerEvents: 'none',
        width: '1px',
      });
      expect(handle).not.toHaveClass('connectable');
      expect(handle).not.toHaveClass('connectablestart');
      expect(handle).not.toHaveClass('connectableend');
      expect(handle).not.toHaveClass('connectionindicator');
    });
  });

  it('renders the debug-pause icon instead of the normal state icon when debugPauseBarrier is set', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{
          label: 'paused-step',
          state: PipelineTaskTaskState.RUNNING,
          debugPauseBarrier: 'before',
        }}
      />,
    );
    expect(document.querySelector('[data-state="PAUSED"]')!).toBeInTheDocument();
    // The normal RUNNING icon must not also render - the badge takes precedence.
    expect(document.querySelector('[data-state="RUNNING"]')).not.toBeInTheDocument();
  });

  it('renders the normal state icon when debugPauseBarrier is absent', () => {
    renderWithProvider(
      <ExecutionNode
        id='exec-1'
        data={{ label: 'running-step', state: PipelineTaskTaskState.RUNNING }}
      />,
    );
    expect(document.querySelector('[data-state="PAUSED"]')).not.toBeInTheDocument();
  });
});

describe('task state presentation', () => {
  it.each([
    [PipelineTaskTaskState.SUCCEEDED, 'Succeeded'],
    [PipelineTaskTaskState.RUNNING, 'Running'],
    [PipelineTaskTaskState.FAILED, 'Failed'],
    [PipelineTaskTaskState.SKIPPED, 'Skipped'],
    [PipelineTaskTaskState.CACHED, 'Cached'],
    [PipelineTaskTaskState.RUNTIME_STATE_UNSPECIFIED, 'Unknown'],
    [undefined, 'Task'],
  ] as const)('announces %s without depending on color', (state, label) => {
    render(
      <ThemeProvider>
        <ReactFlowProvider>
          <ExecutionNode id='task' data={{ label: 'Train', state }} />
        </ReactFlowProvider>
      </ThemeProvider>,
    );
    expect(screen.getByRole('img', { name: 'Task' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Train' })).toHaveAccessibleDescription(label);
    expect(screen.getByRole('button', { name: 'Train' })).toHaveStyle({
      width: '200px',
      height: '56px',
    });
  });

  it('activates task inspection using the keyboard', async () => {
    const inspect = vi.fn();
    render(
      <ThemeProvider>
        <ReactFlowProvider>
          <div onClick={inspect}>
            <ExecutionNode id='task' data={{ label: 'Train' }} />
          </div>
        </ReactFlowProvider>
      </ThemeProvider>,
    );
    await userEvent.tab();
    await userEvent.keyboard('{Enter}');
    expect(inspect).toHaveBeenCalledTimes(1);
  });
});

it('shows status on the right without a subtitle and exposes it on keyboard focus', async () => {
  render(
    <ThemeProvider defaultTheme='dark' storageKey='graph-tooltip-test'>
      <ReactFlowProvider>
        <ExecutionNode
          id='compact'
          data={{ label: 'Train', state: PipelineTaskTaskState.SUCCEEDED }}
        />
      </ReactFlowProvider>
    </ThemeProvider>,
  );
  const node = screen.getByRole('button', { name: 'Train' });
  expect(node.querySelector('.kfp-graph-node-meta')).toBeNull();
  expect(node.querySelector('.kfp-graph-node-status [data-state="SUCCEEDED"]')).toBeInTheDocument();
  expect(node).toHaveAccessibleDescription('Succeeded');
  await userEvent.tab();
  const tooltip = await screen.findByRole('tooltip');
  expect(tooltip).toHaveTextContent('Train · Succeeded');
  expect(tooltip.closest('.kfp-theme')).toHaveClass('dark');
});

it('explains the status icon directly on hover and keyboard focus', async () => {
  const user = userEvent.setup();
  render(
    <ThemeProvider>
      <ReactFlowProvider>
        <ExecutionNode
          id='running'
          data={{ label: 'Train', state: PipelineTaskTaskState.RUNNING }}
        />
      </ReactFlowProvider>
    </ThemeProvider>,
  );
  const status = screen.getByRole('img', { name: 'Running' });
  await user.hover(status);
  expect(await screen.findByRole('tooltip')).toHaveTextContent(/^Running$/);
  await user.unhover(status);
  await user.tab();
  await user.tab();
  expect(status).toHaveFocus();
  expect(await screen.findByRole('tooltip')).toHaveTextContent(/^Running$/);
});
