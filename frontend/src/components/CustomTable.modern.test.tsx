/*
 * Copyright 2026 The Kubeflow Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { createRef, useState, type Ref } from 'react';
import CustomTable from './CustomTable';
import { RunsTable } from './tables/RunsTable';
import type { ListRequest } from 'src/lib/Apis';

function Harness({
  reload,
  controller,
}: {
  controller?: Ref<CustomTable>;
  reload: (request: ListRequest) => Promise<string>;
}) {
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  return (
    <CustomTable
      ref={controller}
      columns={[{ label: 'Run', sortKey: 'name' }]}
      rows={[
        { id: 'one', otherFields: ['Training'] },
        { id: 'two', otherFields: ['Evaluation'] },
      ]}
      reload={reload}
      initialSortColumn='name'
      selectedIds={selectedIds}
      updateSelection={setSelectedIds}
      renderTable={(table) => <RunsTable table={table} onOpenRun={vi.fn()} />}
    />
  );
}
afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
  localStorage.clear();
});

it('resets the request page token when filtering from a later page', async () => {
  const reload = vi.fn(async () => 'next-page');
  render(<Harness reload={reload} />);
  await waitFor(() => expect(screen.getByRole('table')).toHaveAttribute('aria-busy', 'false'));
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await waitFor(() =>
    expect(reload).toHaveBeenLastCalledWith(expect.objectContaining({ pageToken: 'next-page' })),
  );
  await waitFor(() => expect(screen.getByRole('table')).toHaveAttribute('aria-busy', 'false'));
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'Training' } });
  await waitFor(() =>
    expect(reload).toHaveBeenLastCalledWith(
      expect.objectContaining({ pageToken: '', filter: expect.stringContaining('Training') }),
    ),
  );
  expect(screen.getByRole('button', { name: 'Previous page' })).toBeDisabled();
});

it('keeps filter, selection and page size through an explicit controller reload', async () => {
  const reload = vi.fn(async () => '');
  const controller = createRef<CustomTable>();
  render(<Harness reload={reload} controller={controller} />);
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'Training' } });
  await waitFor(() =>
    expect(reload).toHaveBeenLastCalledWith(
      expect.objectContaining({ filter: expect.stringContaining('Training') }),
    ),
  );
  await waitFor(() => expect(screen.getByRole('table')).toHaveAttribute('aria-busy', 'false'));
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select run Training' }));
  expect(
    screen.getByRole('checkbox', { name: 'Select all runs on this page' }),
  ).toBePartiallyChecked();
  fireEvent.change(screen.getByRole('combobox'), { target: { value: '50' } });
  await waitFor(() =>
    expect(reload).toHaveBeenLastCalledWith(
      expect.objectContaining({ pageSize: 50, pageToken: '' }),
    ),
  );
  reload.mockClear();
  await act(async () => {
    await controller.current!.reload();
  });
  expect(reload).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      filter: expect.stringContaining('Training'),
      pageSize: 50,
      pageToken: '',
    }),
  );
  expect(screen.getByRole('checkbox', { name: 'Select run Training' })).toBeChecked();
});

it('keeps paging usable when preference storage cannot be read or written', async () => {
  vi.spyOn(localStorage, 'getItem').mockImplementation(() => {
    throw new Error('denied');
  });
  vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
    throw new Error('denied');
  });
  const reload = vi.fn(async () => '');
  render(<Harness reload={reload} />);
  await waitFor(() => expect(screen.getByRole('table')).toHaveAttribute('aria-busy', 'false'));
  expect(screen.getByRole('combobox')).toHaveValue('20');
  fireEvent.change(screen.getByRole('combobox'), { target: { value: '50' } });
  await waitFor(() =>
    expect(reload).toHaveBeenLastCalledWith(expect.objectContaining({ pageSize: 50 })),
  );
  expect(screen.getByRole('combobox')).toHaveValue('50');
});

it('does not let an older sort response reset newer pagination', async () => {
  let finishOld: (value: string) => void = () => {};
  const reload = vi.fn(async () => '');
  render(<Harness reload={reload} />);
  await waitFor(() => expect(screen.getByRole('table')).toHaveAttribute('aria-busy', 'false'));
  reload.mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        finishOld = resolve;
      }),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Run' }));
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'Training' } });
  await waitFor(() =>
    expect(reload).toHaveBeenLastCalledWith(
      expect.objectContaining({ filter: expect.stringContaining('Training') }),
    ),
  );
  await act(async () => {
    finishOld('stale-next-page');
  });
  expect(screen.getByRole('button', { name: 'Next page' })).toBeDisabled();
});

it('preserves the next cursor after a failed refresh and restores it when the list grows', async () => {
  const controller = createRef<CustomTable>();
  const reload = vi.fn(async (request: ListRequest) => (request.pageToken ? '' : 'page-two'));
  render(<Harness reload={reload} controller={controller} />);
  const next = screen.getByRole('button', { name: 'Next page' });
  const previous = screen.getByRole('button', { name: 'Previous page' });
  await waitFor(() => expect(next).toBeEnabled());
  reload.mockImplementationOnce(async (request) => {
    request.onFailure?.();
    return '';
  });
  await act(async () => {
    await controller.current!.reload();
  });
  expect(next).toBeEnabled();
  fireEvent.click(next);
  await waitFor(() => expect(previous).toBeEnabled());
  expect(next).toBeDisabled();
  await act(async () => {
    await controller.current!.reload();
  });
  fireEvent.click(previous);
  await waitFor(() => expect(previous).toBeDisabled());
  reload.mockResolvedValueOnce('page-three');
  fireEvent.click(next);
  await waitFor(() => expect(previous).toBeEnabled());
  expect(next).toBeEnabled();
});

it('does not reuse the previous page when refreshing during a pending filter reset', async () => {
  const controller = createRef<CustomTable>();
  const reload = vi.fn(async (_request: ListRequest) => 'old-next');
  render(<Harness reload={reload} controller={controller} />);
  const next = screen.getByRole('button', { name: 'Next page' });
  await waitFor(() => expect(next).toBeEnabled());
  fireEvent.click(next);
  await waitFor(() => expect(screen.getByRole('button', { name: 'Previous page' })).toBeEnabled());
  let finish!: (value: string) => void;
  reload.mockImplementationOnce(
    () =>
      new Promise<string>((resolve) => {
        finish = resolve;
      }),
  );
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'Training' } });
  await waitFor(() => expect(finish).toBeDefined());
  await act(async () => {
    await controller.current!.reload();
  });
  expect(reload).toHaveBeenLastCalledWith(
    expect.objectContaining({ filter: expect.stringContaining('Training'), pageToken: '' }),
  );
  await act(async () => {
    finish('obsolete');
  });
  expect(screen.getByRole('button', { name: 'Previous page' })).toBeDisabled();
});
