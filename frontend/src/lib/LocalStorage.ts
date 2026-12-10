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

export enum LocalStorageKey {
  navbarCollapsed = 'navbarCollapsed',
  tablePageSize = 'tablePageSize',
  githubStarPromptVisits = 'githubStarPromptVisits',
  githubStarPromptNextVisit = 'githubStarPromptNextVisit',
}

const GITHUB_STAR_PROMPT_NEVER = 'never';

export class LocalStorage {
  public static hasKey(key: LocalStorageKey): boolean {
    return localStorage.getItem(key) !== null;
  }

  public static isNavbarCollapsed(): boolean {
    return localStorage.getItem(LocalStorageKey.navbarCollapsed) === 'true';
  }

  public static saveNavbarCollapsed(value: boolean): void {
    localStorage.setItem(LocalStorageKey.navbarCollapsed, value.toString());
  }

  public static getTablePageSize(pageId?: string): number {
    const key = pageId
      ? `${LocalStorageKey.tablePageSize}_${pageId}`
      : LocalStorageKey.tablePageSize;
    const value = localStorage.getItem(key);
    const parsed = Number(value);
    return [10, 20, 50, 100].includes(parsed) ? parsed : 10;
  }

  public static saveTablePageSize(value: number, pageId?: string): void {
    const normalizedValue = [10, 20, 50, 100].includes(value) ? value : 10;
    const key = pageId
      ? `${LocalStorageKey.tablePageSize}_${pageId}`
      : LocalStorageKey.tablePageSize;
    localStorage.setItem(key, normalizedValue.toString());
  }

  public static getGitHubStarPromptVisits(): number {
    const parsed = Number(localStorage.getItem(LocalStorageKey.githubStarPromptVisits));
    return Number.isInteger(parsed) && parsed > 0 ? parsed : 0;
  }

  public static saveGitHubStarPromptVisits(value: number): void {
    localStorage.setItem(LocalStorageKey.githubStarPromptVisits, value.toString());
  }

  /** Returns the visit on which the GitHub star prompt shows next, or null if never again. */
  public static getGitHubStarPromptNextVisit(defaultVisit: number): number | null {
    const value = localStorage.getItem(LocalStorageKey.githubStarPromptNextVisit);
    if (value === GITHUB_STAR_PROMPT_NEVER) {
      return null;
    }
    const parsed = Number(value);
    return value !== null && Number.isInteger(parsed) ? parsed : defaultVisit;
  }

  public static saveGitHubStarPromptNextVisit(visit: number | null): void {
    localStorage.setItem(
      LocalStorageKey.githubStarPromptNextVisit,
      visit === null ? GITHUB_STAR_PROMPT_NEVER : visit.toString(),
    );
  }
}
