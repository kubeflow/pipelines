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

import React from 'react';
import { render, screen } from '@testing-library/react';
import { StyledEngineProvider, ThemeProvider } from '@mui/material/styles';
import { forceRenderStyles } from 'typestyle';
import BusyButton from './atoms/BusyButton';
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

    // The same check on what a browser would show. The application's providers put MUI's rules
    // ahead of the components' own, and the weight of each rule decides the rest.
    function renderWithTheme(button: React.ReactElement): HTMLElement {
      render(
        <StyledEngineProvider injectFirst>
          <ThemeProvider theme={Css.theme}>{button}</ThemeProvider>
        </StyledEngineProvider>,
      );
      // typestyle writes its rules on the next frame unless asked to do it now.
      forceRenderStyles();
      return screen.getByRole('button');
    }

    it('shows a white label on a primary action', () => {
      const start = renderWithTheme(
        <BusyButton title='Start' className={Css.commonCss.buttonAction} />,
      );
      expect(start).toHaveClass('MuiButton-colorSecondary');
      const style = getComputedStyle(start);
      expect(style.color).toBe('rgb(255, 255, 255)');
      // Against the theme's blue, which is also what the theme makes a secondary label.
      expect(style.backgroundColor).toBe('rgb(26, 115, 232)');
    });

    it('greys out a disabled button', () => {
      const disabled = renderWithTheme(<BusyButton title='Start' disabled={true} />);
      expect(getComputedStyle(disabled).color).toBe('rgba(0, 0, 0, 0.26)');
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
