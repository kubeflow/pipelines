// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import { fireEvent, render, screen } from '@testing-library/react';
import type { ReactFlowProps, Node, Edge } from '@xyflow/react';
import { FlowElementDataBase } from 'src/components/graph/Constants';
import { nestedArtifactSpec } from 'src/data/test/groupedFlow';
import { convertSubDagToFlowElements } from 'src/lib/v2/StaticFlow';
import { layerNodeId } from 'src/lib/v2/GroupedFlow';
import DagCanvas from './DagCanvas';

// Drive live position changes and drag-stop without depending on jsdom SVG geometry.
vi.mock('@xyflow/react', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@xyflow/react')>()),
  MiniMap: () => null,
  Background: () => null,
  ReactFlow: ({
    nodes,
    children,
    onNodesChange,
    onNodeDragStop,
  }: ReactFlowProps<Node<FlowElementDataBase>, Edge>) => (
    <div>
      {nodes?.map((node) => (
        <button
          key={node.id}
          data-testid={node.id}
          data-draggable={String(node.draggable)}
          data-selected={String(node.selected ?? false)}
          data-measured-width={node.measured?.width}
          data-measured-height={node.measured?.height}
          onMouseMove={() =>
            onNodesChange?.([
              { type: 'position', id: node.id, position: { x: 45, y: 90 }, dragging: true },
            ])
          }
          onContextMenu={() =>
            onNodesChange?.([
              { type: 'dimensions', id: node.id, dimensions: { width: 123, height: 45 } },
            ])
          }
          onClick={(event) =>
            onNodeDragStop?.(
              event.nativeEvent,
              {
                ...node,
                position: node.parentId ? { x: 77, y: 88 } : { x: 17, y: 23 },
              },
              [],
            )
          }
        >
          {JSON.stringify(node.position)}
        </button>
      ))}
      {children}
    </div>
  ),
}));

it('retains React Flow node measurements without changing the pipeline position', () => {
  const resolve = (layers: string[]) => convertSubDagToFlowElements(nestedArtifactSpec, layers);
  render(
    <DagCanvas
      layers={['root']}
      elements={resolve(['root'])}
      getSubDagElements={resolve}
      onElementClick={vi.fn()}
    />,
  );
  const node = screen.getByTestId('task.deploy');
  const position = node.textContent;

  fireEvent.contextMenu(node);

  expect(node).toHaveAttribute('data-measured-width', '123');
  expect(node).toHaveAttribute('data-measured-height', '45');
  expect(node.textContent).toBe(position);
});

it('updates leaves and groups during dragging without changing child-relative positions', () => {
  const resolve = (layers: string[]) => convertSubDagToFlowElements(nestedArtifactSpec, layers);
  render(
    <DagCanvas
      layers={['root']}
      elements={resolve(['root'])}
      getSubDagElements={resolve}
      onElementClick={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Unlock graph' }));
  const leaf = screen.getByTestId('task.deploy');
  expect(leaf).toHaveAttribute('data-draggable', 'true');
  fireEvent.mouseMove(leaf);
  expect(leaf).toHaveTextContent('{"x":45,"y":90}');
  const group = screen.getByTestId('task.workflow');
  const child = screen.getByTestId(layerNodeId(['root', 'workflow'], 'task.prepare'));
  const childPosition = child.textContent;
  expect(group).toHaveAttribute('data-draggable', 'true');
  fireEvent.mouseMove(group);
  expect(group).toHaveTextContent('{"x":45,"y":90}');
  expect(child.textContent).toBe(childPosition);
  fireEvent.click(group);
  expect(group).toHaveTextContent('{"x":17,"y":23}');
  expect(child.textContent).toBe(childPosition);
});

it('still respects a read-only host for both leaves and groups', () => {
  const resolve = (layers: string[]) => convertSubDagToFlowElements(nestedArtifactSpec, layers);
  render(
    <DagCanvas
      layers={['root']}
      elements={resolve(['root'])}
      getSubDagElements={resolve}
      nodesDraggable={false}
      onElementClick={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Unlock graph' }));
  for (const id of ['task.workflow', 'task.deploy']) {
    const node = screen.getByTestId(id);
    const position = node.textContent;
    expect(node).toHaveAttribute('data-draggable', 'false');
    fireEvent.mouseMove(node);
    fireEvent.click(node);
    expect(node.textContent).toBe(position);
  }
});

it('rejects live drag updates while locked, including after a refresh', () => {
  const resolve = (layers: string[]) => convertSubDagToFlowElements(nestedArtifactSpec, layers);
  const options = {
    layers: ['root'],
    elements: resolve(['root']),
    getSubDagElements: resolve,
    onElementClick: vi.fn(),
  };
  const { rerender } = render(<DagCanvas {...options} />);
  expect(screen.getByRole('button', { name: 'Unlock graph' })).toBeInTheDocument();
  rerender(<DagCanvas {...options} elements={resolve(['root'])} />);
  for (const id of ['task.workflow', 'task.deploy']) {
    const node = screen.getByTestId(id);
    const position = node.textContent;
    fireEvent.mouseMove(node);
    fireEvent.click(node);
    expect(node.textContent).toBe(position);
  }
  fireEvent.click(screen.getByRole('button', { name: 'Unlock graph' }));
  fireEvent.mouseMove(screen.getByTestId('task.workflow'));
  expect(screen.getByTestId('task.workflow')).toHaveTextContent('{"x":45,"y":90}');
});

it('marks only the selected layer instance, not its flat namesake, as selected', () => {
  const resolve = (layers: string[]) => convertSubDagToFlowElements(nestedArtifactSpec, layers);
  const layers = ['root', 'workflow', 'fit'];
  const nested = resolve(layers).find((element) => element.id === 'task.train')!;
  render(
    <DagCanvas
      layers={['root']}
      elements={[
        ...resolve(['root']),
        {
          id: 'task.train',
          type: 'EXECUTION',
          data: { label: 'Root train' },
          position: { x: 0, y: 0 },
        },
      ]}
      getSubDagElements={resolve}
      selectedElement={{ element: nested, layers }}
      onElementClick={vi.fn()}
    />,
  );
  expect(screen.getByTestId(layerNodeId(layers, 'task.train'))).toHaveAttribute(
    'data-selected',
    'true',
  );
  expect(screen.getByTestId('task.train')).toHaveAttribute('data-selected', 'false');
  fireEvent.click(screen.getByRole('button', { name: 'Collapse all' }));
  expect(screen.getByTestId('task.train')).toHaveAttribute('data-selected', 'false');
});

it('preserves nested task drag positions across data refreshes', () => {
  const resolve = (layers: string[]) => convertSubDagToFlowElements(nestedArtifactSpec, layers);
  const id = layerNodeId(['root', 'workflow', 'fit'], 'task.train');
  const canvas = () => (
    <DagCanvas
      layers={['root']}
      elements={resolve(['root'])}
      getSubDagElements={resolve}
      onElementClick={vi.fn()}
    />
  );
  const { rerender } = render(canvas());
  fireEvent.click(screen.getByRole('button', { name: 'Unlock graph' }));
  fireEvent.click(screen.getByTestId(id));
  expect(screen.getByTestId(id)).toHaveTextContent('{"x":77,"y":88}');
  rerender(canvas());
  expect(screen.getByTestId(id)).toHaveTextContent('{"x":77,"y":88}');
});
