/*
 * Copyright 2018 The Kubeflow Authors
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

import { LocalStorage, LocalStorageKey } from './LocalStorage';

describe('LocalStorage', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    localStorage.clear();
  });

  it('returns false for hasKey when key does not exist', () => {
    expect(LocalStorage.hasKey(LocalStorageKey.navbarCollapsed)).toBe(false);
  });

  it('returns true for hasKey when key exists', () => {
    localStorage.setItem(LocalStorageKey.navbarCollapsed, 'false');
    expect(LocalStorage.hasKey(LocalStorageKey.navbarCollapsed)).toBe(true);
  });

  it('reads and writes navbar collapsed state', () => {
    LocalStorage.saveNavbarCollapsed(true);
    expect(LocalStorage.isNavbarCollapsed()).toBe(true);
  });

  it('returns default page size of 20 when no value is saved', () => {
    expect(LocalStorage.getTablePageSize()).toBe(20);
  });

  it('reads and writes table page size', () => {
    LocalStorage.saveTablePageSize(50);
    expect(LocalStorage.getTablePageSize()).toBe(50);
  });

  it('returns default page size for invalid stored values', () => {
    localStorage.setItem(LocalStorageKey.tablePageSize, '25');
    expect(LocalStorage.getTablePageSize()).toBe(20);
  });

  it('accepts all valid page size options', () => {
    for (const size of [10, 20, 50, 100]) {
      LocalStorage.saveTablePageSize(size);
      expect(LocalStorage.getTablePageSize()).toBe(size);
    }
  });

  it('stores page size per page independently', () => {
    LocalStorage.saveTablePageSize(50, 'runs');
    LocalStorage.saveTablePageSize(20, 'experiments');
    expect(LocalStorage.getTablePageSize('runs')).toBe(50);
    expect(LocalStorage.getTablePageSize('experiments')).toBe(20);
  });

  it('returns default for a page with no saved value', () => {
    LocalStorage.saveTablePageSize(50, 'runs');
    expect(LocalStorage.getTablePageSize('pipelines')).toBe(20);
  });
});

it('keeps navigation usable when storage reads or writes are blocked', () => {
  const read = vi.spyOn(localStorage, 'getItem').mockImplementation(() => {
    throw new Error('blocked');
  });
  const write = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
    throw new Error('quota');
  });
  try {
    expect(LocalStorage.isNavbarCollapsed()).toBe(false);
    expect(() => LocalStorage.saveNavbarCollapsed(true)).not.toThrow();
    expect(read).toHaveBeenCalled();
    expect(write).toHaveBeenCalled();
  } finally {
    read.mockRestore();
    write.mockRestore();
  }
});

it.each([undefined, 'runs'])(
  'keeps page sizing usable when storage is blocked for %s',
  (pageId) => {
    const read = vi.spyOn(localStorage, 'getItem').mockImplementation(() => {
      throw new Error('blocked');
    });
    const write = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new Error('quota');
    });
    try {
      expect(LocalStorage.getTablePageSize(pageId)).toBe(20);
      expect(() => LocalStorage.saveTablePageSize(50, pageId)).not.toThrow();
      expect(read).toHaveBeenCalled();
      expect(write).toHaveBeenCalled();
    } finally {
      read.mockRestore();
      write.mockRestore();
    }
  },
);

it('keeps page sizing usable when accessing localStorage itself throws', () => {
  const storage = vi.spyOn(window, 'localStorage', 'get').mockImplementation(() => {
    throw new Error('SecurityError');
  });
  try {
    expect(LocalStorage.getTablePageSize('runs')).toBe(20);
    expect(() => LocalStorage.saveTablePageSize(50, 'runs')).not.toThrow();
  } finally {
    storage.mockRestore();
  }
});

it('retains an explicitly saved ten-row preference', () => {
  LocalStorage.saveTablePageSize(10, 'runs');
  expect(LocalStorage.getTablePageSize('runs')).toBe(10);
});

it('persists and resets column sizes independently for each table', () => {
  LocalStorage.saveTableColumnWidths('runs', [240, 120]);
  expect(LocalStorage.getTableColumnWidths('runs')).toEqual([240, 120]);
  expect(LocalStorage.getTableColumnWidths('artifacts')).toBeUndefined();
  LocalStorage.saveTableColumnWidths('runs');
  expect(LocalStorage.getTableColumnWidths('runs')).toBeUndefined();
});

it.each(['null', '{}', '[1, 200]', '[2001]', '["200"]', 'invalid'])(
  'ignores malformed column sizes: %s',
  (value) => {
    localStorage.setItem('tableColumnWidths_invalid', value);
    expect(LocalStorage.getTableColumnWidths('invalid')).toBeUndefined();
  },
);

it('persists the flexible column and clears it with width reset', () => {
  LocalStorage.saveTableColumnWidths('flex-test', [120, 240], 1);
  expect(LocalStorage.getTableFlexibleColumn('flex-test')).toBe(1);
  expect(LocalStorage.getTableColumnWidths('flex-test')).toEqual([120, 240]);
  LocalStorage.saveTableColumnWidths('flex-test');
  expect(LocalStorage.getTableFlexibleColumn('flex-test')).toBeUndefined();
});
