/*
 * Copyright 2021 The Kubeflow Authors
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
import { Tooltip } from '@base-ui/react/tooltip';
import { useTheme } from 'src/components/shell/ThemeProvider';
import {
  Box,
  Info,
  CirclePause,
  CircleCheck,
  CircleX,
  LoaderCircle,
  SkipForward,
  Database,
  CircleHelp,
  TriangleAlert,
} from 'lucide-react';
import { PipelineTaskTaskState } from 'src/apisv2/run';
import { ExecutionFlowElementData, GRAPH_NODE_HEIGHT, GRAPH_NODE_WIDTH } from './Constants';
import { ReadOnlyNodeHandles } from './ReadOnlyNodeHandles';
import { getTaskStatus } from 'src/lib/StatusUtils';
import './Graph.css';

export interface ExecutionNodeProps {
  id: string;
  selected?: boolean;
  data: ExecutionFlowElementData;
}

export function TaskStateIndicator({
  state,
  warning = false,
}: {
  state?: PipelineTaskTaskState;
  warning?: boolean;
}) {
  if (warning) {
    return (
      <TriangleAlert
        className='kfp-graph-state-icon'
        data-state='WARNING'
        style={{ color: 'var(--status-warning)' }}
        size={16}
        aria-hidden='true'
      />
    );
  }
  if (state === undefined) return null;
  const Icon =
    {
      SUCCEEDED: CircleCheck,
      FAILED: CircleX,
      RUNNING: LoaderCircle,
      SKIPPED: SkipForward,
      CACHED: Database,
      RUNTIME_STATE_UNSPECIFIED: CircleHelp,
    }[state] || CircleHelp;
  return <Icon className='kfp-graph-state-icon' data-state={state} size={16} aria-hidden='true' />;
}

/** Focusable status help is shared by task cards and nested group headers. */
export function TaskStatusTooltip({
  state,
  warning = false,
  className,
  id,
  testId,
}: {
  state?: PipelineTaskTaskState;
  warning?: boolean;
  className: string;
  id?: string;
  testId?: string;
}) {
  const { themeClassName } = useTheme();
  const label = warning ? 'Pod lifecycle warning' : getTaskStatus(state).label;
  if (state === undefined && !warning) {
    return (
      <span
        className={className}
        id={id}
        data-testid={testId}
        data-empty='true'
        aria-hidden='true'
      />
    );
  }
  return (
    <Tooltip.Root>
      <Tooltip.Trigger
        render={<span />}
        tabIndex={0}
        role='img'
        aria-label={label}
        className={className}
        id={id}
        data-testid={testId}
        delay={150}
      >
        <TaskStateIndicator state={state} warning={warning} />
      </Tooltip.Trigger>
      <Tooltip.Portal className={themeClassName}>
        <Tooltip.Positioner side='top' sideOffset={6}>
          <Tooltip.Popup role='tooltip' className='kfp-graph-tooltip'>
            {label}
          </Tooltip.Popup>
        </Tooltip.Positioner>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

export function getLifecycleStatusLabel(label: string, category?: string) {
  return `${label}, pod lifecycle ${isUnclassifiedLifecycle(category) ? 'status' : 'warning'}`;
}

// An unclassified message is a raw status, not a known problem, so it is shown in blue.
export function isUnclassifiedLifecycle(category?: string) {
  return category === 'unknown';
}

const LIFECYCLE_CATEGORY_LABELS: Record<string, string> = {
  'image-pull': 'Image pull problem',
  scheduling: 'Scheduling problem',
  runtime: 'Runtime problem',
  admission: 'Admission problem',
  unknown: 'Pod status',
};

export function getLifecycleCategoryLabel(category?: string) {
  return (category && LIFECYCLE_CATEGORY_LABELS[category]) || 'Pod lifecycle warning';
}

export interface LifecycleTooltipState {
  open: boolean;
  // Stable id for the tooltip content, referenced by aria-describedby on the focusable
  // control so screen readers announce the category + Kubernetes message, not just the label.
  tooltipId: string;
  onOpen: () => void;
  onClose: () => void;
  // Spread onto the node's focusable control so the tooltip also opens on keyboard focus
  // and the control exposes aria-describedby pointing at the tooltip content. Escape is an
  // explicit dismissal; mouse leave alone never closes the tooltip while focus is on.
  focusProps: {
    onFocus: () => void;
    onBlur: () => void;
    onKeyDown: (event: React.KeyboardEvent) => void;
    'aria-describedby'?: string;
  };
}

// The tooltip hangs off the status icon, which is not focusable, so keyboard focus on the
// node's button is tracked here and opens the same tooltip. Escape closes it again.
//
// enabled says whether the node renders a lifecycle tooltip at all. Without one, focusing the
// button must not open anything or point aria-describedby at an id that is not in the DOM, so the
// caller passes the same condition it uses to render the status icon.
export function useLifecycleTooltip(enabled = true): LifecycleTooltipState {
  const tooltipId = React.useId();
  const [hovered, setHovered] = React.useState(false);
  const [focused, setFocused] = React.useState(false);
  const open = enabled && (hovered || focused);
  return {
    open,
    tooltipId,
    onOpen: () => setHovered(true),
    // Only clear hovered here so the tooltip stays
    // open while the button still has keyboard focus. Focus is cleared on blur below.
    onClose: () => setHovered(false),
    focusProps: {
      onFocus: () => setFocused(true),
      onBlur: () => setFocused(false),
      // Escape is the explicit dismissal: clear both so a hovered+focused tooltip closes
      // without waiting for the pointer to leave or focus to move.
      onKeyDown: (event: React.KeyboardEvent) => {
        if (event.key === 'Escape') {
          setFocused(false);
          setHovered(false);
        }
      },
      'aria-describedby': open ? tooltipId : undefined,
    },
  };
}

export function LifecycleMessage({ message, category }: { message: string; category?: string }) {
  return (
    <>
      <strong>{getLifecycleCategoryLabel(category)}</strong>
      <div
        style={{
          display: '-webkit-box',
          WebkitLineClamp: 6,
          WebkitBoxOrient: 'vertical',
          overflow: 'hidden',
          overflowWrap: 'anywhere',
          whiteSpace: 'pre-wrap',
        }}
      >
        {message}
      </div>
      <small>Select the node, then Details, to see the full message.</small>
    </>
  );
}
export function LifecycleIndicator({
  state,
  category,
}: {
  state?: PipelineTaskTaskState;
  category?: string;
}) {
  if (state === PipelineTaskTaskState.FAILED) return <TaskStateIndicator state={state} />;
  return category === 'unknown' ? (
    <Info
      aria-hidden='true'
      size={16}
      data-state='INFO'
      style={{ color: 'var(--status-running)' }}
    />
  ) : (
    <TaskStateIndicator warning />
  );
}
export default function ExecutionNode({ id, data, selected }: ExecutionNodeProps) {
  const { themeClassName } = useTheme();
  const message = data.debugPauseBarrier ? undefined : data.lifecycleMessage;
  const help = useLifecycleTooltip(!!message);
  const hasStatus = !!message && data.state !== PipelineTaskTaskState.FAILED;
  const status = getTaskStatus(data.state);
  const statusLabel = data.debugPauseBarrier ? 'Paused for debugging' : status.label;
  return (
    <>
      <Tooltip.Root open={message ? help.open : undefined}>
        <Tooltip.Trigger
          render={<button type='button' />}
          delay={150}
          className='kfp-graph-node'
          data-selected={selected || undefined}
          style={{ width: GRAPH_NODE_WIDTH, height: GRAPH_NODE_HEIGHT }}
          data-tone={
            data.debugPauseBarrier
              ? 'neutral'
              : hasStatus
                ? data.lifecycleCategory === 'unknown'
                  ? 'running'
                  : 'warning'
                : status.tone
          }
          title={data.state === undefined ? data.label : undefined}
          aria-label={
            hasStatus ? getLifecycleStatusLabel(data.label, data.lifecycleCategory) : data.label
          }
          {...(message
            ? {
                ...help.focusProps,
                'aria-describedby': [`${id}-status`, help.focusProps['aria-describedby']]
                  .filter(Boolean)
                  .join(' '),
                onMouseEnter: help.onOpen,
                onMouseLeave: help.onClose,
              }
            : { 'aria-describedby': `${id}-status` })}
        >
          <Box
            className='kfp-graph-type-icon'
            data-kind='component'
            size={16}
            role='img'
            aria-label='Task'
          />
          <span className='kfp-graph-node-copy'>
            <span className='kfp-graph-node-name' id={id} title={message ? data.label : undefined}>
              {data.label}
            </span>
          </span>
          {data.debugPauseBarrier ? (
            <span className='kfp-graph-node-status'>
              <CirclePause aria-hidden size={16} data-state='PAUSED' />
            </span>
          ) : message ? (
            <span className='kfp-graph-node-status'>
              <LifecycleIndicator state={data.state} category={data.lifecycleCategory} />
            </span>
          ) : (
            <TaskStatusTooltip className='kfp-graph-node-status' state={data.state} />
          )}
          <span className='sr-only' id={`${id}-status`}>
            {statusLabel}
          </span>
        </Tooltip.Trigger>
        <Tooltip.Portal className={themeClassName}>
          <Tooltip.Positioner side='top' sideOffset={6}>
            <Tooltip.Popup
              role='tooltip'
              id={message ? help.tooltipId : undefined}
              data-testid={message ? 'lifecycle-tooltip' : undefined}
              className='kfp-graph-tooltip'
            >
              {message ? (
                <LifecycleMessage message={message} category={data.lifecycleCategory} />
              ) : (
                <>
                  {data.label} · {statusLabel}
                </>
              )}
            </Tooltip.Popup>
          </Tooltip.Positioner>
        </Tooltip.Portal>
      </Tooltip.Root>
      <ReadOnlyNodeHandles />
    </>
  );
}
