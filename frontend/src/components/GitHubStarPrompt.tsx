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
import CloseIcon from '@mui/icons-material/Close';
import StarIcon from '@mui/icons-material/Star';
import StarBorderIcon from '@mui/icons-material/StarBorder';
import { Button, IconButton, Snackbar } from '@mui/material';
import { classes, stylesheet } from 'typestyle';
import { color, fontsize } from 'src/Css';
import { LocalStorage } from 'src/lib/LocalStorage';
import { ExternalLinks } from './Router';

/** UI load on which the prompt first appears, so first-time users are not interrupted. */
export const GITHUB_STAR_PROMPT_FIRST_VISIT = 3;
/** UI loads to wait after "Later" before prompting again. */
export const GITHUB_STAR_PROMPT_SNOOZE_VISITS = 10;

const css = stylesheet({
  card: {
    background: color.background,
    border: `1px solid ${color.divider}`,
    borderRadius: 12,
    boxShadow: '0 4px 16px rgba(0, 0, 0, 0.16)',
    boxSizing: 'border-box',
    color: color.strong,
    padding: 20,
    position: 'relative',
    width: 380,
  },
  close: {
    $nest: {
      '&:hover': { background: color.lightGrey },
    },
    background: color.background,
    border: `1px solid ${color.divider}`,
    height: 28,
    position: 'absolute',
    right: -12,
    top: -12,
    width: 28,
  },
  title: {
    alignItems: 'center',
    display: 'flex',
    fontSize: fontsize.medium,
    fontWeight: 500,
    gap: 8,
    margin: 0,
  },
  star: {
    color: color.alert,
  },
  body: {
    color: color.grey,
    fontSize: fontsize.base,
    lineHeight: 1.5,
    margin: '12px 0 16px',
  },
  actions: {
    display: 'flex',
    gap: 12,
  },
  button: {
    borderRadius: 8,
    color: color.strong,
    fontSize: fontsize.base,
    padding: '8px 16px',
    textTransform: 'none',
  },
  starButton: {
    $nest: {
      '&:hover': { background: '#fdefc3' },
    },
    background: '#fef7e0', // Google yellow 50
    flexGrow: 1,
  },
  laterButton: {
    $nest: {
      '&:hover': { background: color.divider },
    },
    background: color.lightGrey,
    minWidth: 120,
  },
});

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
export function GitHubStarPrompt(): React.JSX.Element {
  // Re-read the saved choice so a remount, such as error-boundary recovery, keeps it closed.
  const [open, setOpen] = React.useState(isGitHubStarPromptDue);

  const hide = (persist: () => void) => {
    persist();
    setOpen(false);
  };

  return (
    <Snackbar open={open} anchorOrigin={{ vertical: 'bottom', horizontal: 'right' }}>
      <div className={css.card} role='dialog' aria-labelledby='github-star-prompt-title'>
        <IconButton
          className={css.close}
          aria-label='Close'
          size='small'
          onClick={() => hide(dismissForever)}
        >
          <CloseIcon fontSize='small' />
        </IconButton>
        <h2 id='github-star-prompt-title' className={css.title}>
          <StarIcon className={css.star} />
          Enjoying Kubeflow Pipelines?
        </h2>
        <p className={css.body}>
          Kubeflow Pipelines is open source. If it helped today, a GitHub star helps other
          developers find it.
        </p>
        <div className={css.actions}>
          <Button
            className={classes(css.button, css.starButton)}
            href={ExternalLinks.GITHUB}
            target='_blank'
            rel='noopener'
            startIcon={<StarBorderIcon />}
            onClick={() => hide(dismissForever)}
          >
            Star on GitHub
          </Button>
          <Button className={classes(css.button, css.laterButton)} onClick={() => hide(snooze)}>
            Later
          </Button>
        </div>
      </div>
    </Snackbar>
  );
}
