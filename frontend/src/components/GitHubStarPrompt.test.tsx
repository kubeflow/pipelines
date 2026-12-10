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

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import {
  GITHUB_STAR_PROMPT_FIRST_VISIT,
  GITHUB_STAR_PROMPT_SNOOZE_VISITS,
  GitHubStarPrompt,
} from './GitHubStarPrompt';

const TITLE = 'Enjoying Kubeflow Pipelines?';

/** Mounts the prompt as one UI load and reports whether it showed. */
function visit(): boolean {
  const { unmount } = render(<GitHubStarPrompt />);
  const shown = screen.queryByText(TITLE) !== null;
  unmount();
  return shown;
}

function visitUntilShown(): number {
  for (let i = 1; i <= 50; i++) {
    if (visit()) {
      return i;
    }
  }
  throw new Error('prompt never shown');
}

describe('GitHubStarPrompt', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => localStorage.clear());

  it('waits for a returning user before showing', () => {
    expect(visitUntilShown()).toBe(GITHUB_STAR_PROMPT_FIRST_VISIT);
  });

  it('links to the GitHub repository and never shows again after starring', async () => {
    for (let i = 1; i < GITHUB_STAR_PROMPT_FIRST_VISIT; i++) visit();
    render(<GitHubStarPrompt />);

    const star = screen.getByRole('link', { name: 'Star on GitHub' });
    expect(star).toHaveAttribute('href', 'https://github.com/kubeflow/pipelines');
    expect(star).toHaveAttribute('target', '_blank');
    fireEvent.click(star);
    await waitFor(() => expect(screen.queryByText(TITLE)).toBeNull());

    for (let i = 0; i < 2 * GITHUB_STAR_PROMPT_SNOOZE_VISITS; i++) expect(visit()).toBe(false);
  });

  it('never shows again after closing', async () => {
    for (let i = 1; i < GITHUB_STAR_PROMPT_FIRST_VISIT; i++) visit();
    render(<GitHubStarPrompt />);

    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(screen.queryByText(TITLE)).toBeNull());

    for (let i = 0; i < 2 * GITHUB_STAR_PROMPT_SNOOZE_VISITS; i++) expect(visit()).toBe(false);
  });

  it('shows again after the snooze when the user picks Later', async () => {
    for (let i = 1; i < GITHUB_STAR_PROMPT_FIRST_VISIT; i++) visit();
    render(<GitHubStarPrompt />);

    fireEvent.click(screen.getByRole('button', { name: 'Later' }));
    await waitFor(() => expect(screen.queryByText(TITLE)).toBeNull());

    expect(visitUntilShown()).toBe(GITHUB_STAR_PROMPT_SNOOZE_VISITS);
  });
});
