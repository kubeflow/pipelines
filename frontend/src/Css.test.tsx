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

import { spacing, _paddingInternal } from './Css';
import * as Css from './Css';

describe('Css', () => {
  describe('theme typography', () => {
    it('uses a numeric base font size and valid derived variant sizes', () => {
      expect(typeof Css.theme.typography.fontSize).toBe('number');
      expect(Number.isFinite(Css.theme.typography.fontSize)).toBe(true);
      expect(String(Css.theme.typography.body1.fontSize)).not.toContain('NaN');
      expect(String(Css.theme.typography.body2.fontSize)).not.toContain('NaN');
    });
  });

  describe('theme buttons', () => {
    // Components restyle their buttons with one class of their own: tabs drop the border,
    // primary actions set a white label. A themed rule that selects with a second class outranks
    // all of them whatever the order of the stylesheets, which is how tabs once got boxes and
    // primary actions invisible labels.
    it('styles text buttons with rules that a component class can override', () => {
      const text = Css.theme.components?.MuiButton?.styleOverrides?.text as Record<string, unknown>;
      const nested = Object.keys(text).filter((key) => key.startsWith('&'));
      expect(nested).toEqual([
        '&:where(.MuiButton-colorPrimary)',
        '&:where(.MuiButton-colorSecondary)',
      ]);
    });
  });

  describe('padding', () => {
    it('returns padding units in all directions by default', () => {
      expect(_paddingInternal()).toEqual({
        paddingBottom: spacing.base,
        paddingLeft: spacing.base,
        paddingRight: spacing.base,
        paddingTop: spacing.base,
      });
    });

    it('returns specified padding units in all directions', () => {
      expect(_paddingInternal(100)).toEqual({
        paddingBottom: 100,
        paddingLeft: 100,
        paddingRight: 100,
        paddingTop: 100,
      });
    });

    it('returns default units in specified directions', () => {
      expect(_paddingInternal(undefined, 'lr')).toEqual({
        paddingLeft: spacing.base,
        paddingRight: spacing.base,
      });
    });

    it('returns a non-empty CSS class name', () => {
      const result = Css.padding(100, 'lr');
      expect(typeof result).toBe('string');
      expect(result.length).toBeGreaterThan(0);
    });
  });
});
