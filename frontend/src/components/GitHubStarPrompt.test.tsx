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

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { vi } from 'vitest';
import { LocalStorage } from 'src/lib/LocalStorage';
import {
  GITHUB_STAR_PROMPT_FIRST_VISIT,
  GITHUB_STAR_PROMPT_SNOOZE_VISITS,
  GitHubStarPrompt,
  recordGitHubStarPromptLoad,
} from './GitHubStarPrompt';

const TITLE = 'Enjoying Kubeflow Pipelines?';

/** Records UI loads until the prompt is due and returns how many loads that took. */
function loadsUntilDue(): number {
  for (let i = 1; i <= 50; i++) {
    if (recordGitHubStarPromptLoad()) {
      return i;
    }
  }
  return Infinity;
}

/** Records loads up to the first one where the prompt is due, then shows it. */
function showPrompt(): void {
  expect(loadsUntilDue()).toBe(GITHUB_STAR_PROMPT_FIRST_VISIT);
  render(<GitHubStarPrompt />);
}

async function expectClosed(): Promise<void> {
  await waitFor(() => expect(screen.queryByText(TITLE)).toBeNull());
}

function failStorageWrites(): void {
  const storage = localStorage;
  vi.stubGlobal('localStorage', {
    getItem: (key: string) => storage.getItem(key),
    setItem: () => {
      throw new DOMException('Storage is full', 'QuotaExceededError');
    },
  });
}

describe('GitHubStarPrompt', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  it('waits for a returning user before showing', () => {
    expect(loadsUntilDue()).toBe(GITHUB_STAR_PROMPT_FIRST_VISIT);
  });

  it('links to the GitHub repository and never shows again after starring', async () => {
    showPrompt();

    const star = screen.getByRole('link', { name: 'Star on GitHub' });
    expect(star).toHaveAttribute('href', 'https://github.com/kubeflow/pipelines');
    expect(star).toHaveAttribute('target', '_blank');
    fireEvent.click(star);

    await expectClosed();
    expect(loadsUntilDue()).toBe(Infinity);
  });

  it('never shows again after closing', async () => {
    showPrompt();

    fireEvent.click(screen.getByRole('button', { name: 'Close' }));

    await expectClosed();
    expect(loadsUntilDue()).toBe(Infinity);
  });

  it('shows again after the snooze when the user picks Later', async () => {
    showPrompt();

    fireEvent.click(screen.getByRole('button', { name: 'Later' }));

    await expectClosed();
    expect(loadsUntilDue()).toBe(GITHUB_STAR_PROMPT_SNOOZE_VISITS);
  });

  it('snoozes from the latest load when other tabs loaded the UI meanwhile', async () => {
    showPrompt();
    // Other tabs load the UI while this prompt stays open.
    for (let i = 0; i < 4; i++) recordGitHubStarPromptLoad();

    fireEvent.click(screen.getByRole('button', { name: 'Later' }));

    await expectClosed();
    expect(loadsUntilDue()).toBe(GITHUB_STAR_PROMPT_SNOOZE_VISITS);
  });

  it('keeps a dismissal from another tab when this tab picks Later', async () => {
    showPrompt();
    // Another tab closes its prompt for good while this one stays open.
    LocalStorage.saveGitHubStarPromptNextVisit(null);

    fireEvent.click(screen.getByRole('button', { name: 'Later' }));

    await expectClosed();
    expect(loadsUntilDue()).toBe(Infinity);
  });

  it('skips the prompt instead of throwing when storage is full', () => {
    failStorageWrites();
    expect(loadsUntilDue()).toBe(Infinity);
  });

  it.each(['Close', 'Later'])('still closes on %s when storage is full', async (name) => {
    showPrompt();
    failStorageWrites();

    fireEvent.click(screen.getByRole('button', { name }));

    await expectClosed();
  });

  it('still closes on Star on GitHub when storage is full', async () => {
    showPrompt();
    failStorageWrites();

    fireEvent.click(screen.getByRole('link', { name: 'Star on GitHub' }));

    await expectClosed();
  });

  it.each(['Close', 'Later'])('stays closed after %s when the page remounts', async (name) => {
    showPrompt();
    fireEvent.click(screen.getByRole('button', { name }));
    await expectClosed();

    // Error-boundary recovery remounts the prompt without a new page load.
    cleanup();
    render(<GitHubStarPrompt />);

    expect(screen.queryByText(TITLE)).toBeNull();
  });
});
