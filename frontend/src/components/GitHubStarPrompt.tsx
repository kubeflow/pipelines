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

import * as React from 'react';
import { Star, X } from 'lucide-react';
import { LocalStorage } from 'src/lib/LocalStorage';
import { ExternalLinks } from './Router';

/** UI load on which the prompt first appears, so first-time users are not interrupted. */
export const GITHUB_STAR_PROMPT_FIRST_VISIT = 3;
/** UI loads to wait after "Later" before prompting again. */
export const GITHUB_STAR_PROMPT_SNOOZE_VISITS = 10;

/**
 * Storage can be full or blocked (QuotaExceededError, SecurityError). The prompt is optional, so a
 * storage failure must never surface in the UI: skip the prompt, or close it without persisting.
 */
function withStorage<T>(fallback: T, access: () => T): T {
  try {
    return access();
  } catch (e) {
    if (e instanceof DOMException) {
      return fallback;
    }
    throw e;
  }
}

/** Whether the prompt is due on the current load. Reads storage only; does not count a load. */
function isGitHubStarPromptDue(): boolean {
  return withStorage(false, () => {
    const nextVisit = LocalStorage.getGitHubStarPromptNextVisit(GITHUB_STAR_PROMPT_FIRST_VISIT);
    return nextVisit !== null && LocalStorage.getGitHubStarPromptVisits() >= nextVisit;
  });
}

/**
 * Counts this UI load and returns whether the prompt is due. Call it once per page load, not per
 * render or mount, so StrictMode and remounts do not count extra loads.
 */
export function recordGitHubStarPromptLoad(): boolean {
  return withStorage(false, () => {
    LocalStorage.saveGitHubStarPromptVisits(LocalStorage.getGitHubStarPromptVisits() + 1);
    return isGitHubStarPromptDue();
  });
}

function dismissForever(): void {
  withStorage(undefined, () => LocalStorage.saveGitHubStarPromptNextVisit(null));
}

function snooze(): void {
  withStorage(undefined, () => {
    // Another tab may have dismissed the prompt for good or counted more loads since this one.
    if (LocalStorage.getGitHubStarPromptNextVisit(GITHUB_STAR_PROMPT_FIRST_VISIT) === null) {
      return;
    }
    LocalStorage.saveGitHubStarPromptNextVisit(
      LocalStorage.getGitHubStarPromptVisits() + GITHUB_STAR_PROMPT_SNOOZE_VISITS,
    );
  });
}

/**
 * Non-blocking card in the lower-right corner that asks returning users to star the project.
 * Render it only when recordGitHubStarPromptLoad() reports the prompt is due. Starring or
 * closing hides it for good; "Later" snoozes it for a number of UI loads.
 */
export function GitHubStarPrompt(): React.JSX.Element | null {
  // Re-read the saved choice so a remount, such as error-boundary recovery, keeps it closed.
  const [open, setOpen] = React.useState(isGitHubStarPromptDue);

  const hide = (persist: () => void) => {
    persist();
    setOpen(false);
  };

  if (!open) return null;
  return (
    <div
      role='dialog'
      aria-labelledby='github-star-prompt-title'
      className='fixed bottom-4 right-4 z-50 w-[min(380px,calc(100vw-2rem))] rounded-xl border bg-background p-5 text-foreground shadow-lg'
    >
      <button
        type='button'
        className='absolute top-1 right-1 rounded p-1 hover:bg-muted'
        aria-label='Close'
        onClick={() => hide(dismissForever)}
      >
        <X size={18} aria-hidden />
      </button>
      <h2 id='github-star-prompt-title' className='flex items-center gap-2 pr-4 font-medium'>
        <Star size={18} aria-hidden />
        Enjoying Kubeflow Pipelines?
      </h2>
      <p className='my-3 text-sm text-muted-foreground'>
        Kubeflow Pipelines is open source. If it helped today, a GitHub star helps other developers
        find it.
      </p>
      <div className='flex flex-wrap gap-3'>
        <a
          className='flex items-center gap-2 rounded-lg bg-primary px-4 py-2 text-primary-foreground'
          href={ExternalLinks.GITHUB}
          target='_blank'
          rel='noopener'
          onClick={() => hide(dismissForever)}
        >
          <Star size={16} aria-hidden /> Star on GitHub
        </a>
        <button
          type='button'
          className='rounded-lg bg-muted px-4 py-2'
          onClick={() => hide(snooze)}
        >
          Later
        </button>
      </div>
    </div>
  );
}
