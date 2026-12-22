/*
 * Copyright 2023 The Kubeflow Authors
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
import { classes } from 'typestyle';
import { commonCss, padding } from '../Css';
import { PipelineTabsHeaders } from '../pages/PrivateAndSharedPipelines';

import { Radio, Tooltip, FormControlLabel } from '@mui/material';

export interface PrivateSharedSelectorProps {
  // Controlled by the parent, which also decides what the upload sends.
  isPrivate: boolean;
  onChange: (isPrivate: boolean) => void;
}

export enum PipelineButtonTooltips {
  PRIVATE = 'Owned by this namespace: only people with access to it can change the pipeline. You can also share it with selected namespaces, which can then view and run it.',
  SHARED = 'Everyone in your organization will be able to view and use this pipeline.',
}

const PrivateSharedSelector: React.FC<PrivateSharedSelectorProps> = (
  props,
): React.JSX.Element | null => {
  return (
    <React.Fragment>
      <div>Select if the new pipeline will be private or shared.</div>
      <div className={classes(commonCss.flex, padding(10, 'b'))}>
        <Tooltip title={PipelineButtonTooltips.PRIVATE} placement='top-start'>
          <FormControlLabel
            id='createNewPrivatePipelineBtn'
            label={PipelineTabsHeaders.PRIVATE}
            checked={props.isPrivate}
            control={<Radio color='primary' />}
            onChange={() => props.onChange(true)}
          />
        </Tooltip>
        <Tooltip title={PipelineButtonTooltips.SHARED} placement='top-start'>
          <FormControlLabel
            id='createNewSharedPipelineBtn'
            label={PipelineTabsHeaders.SHARED}
            checked={!props.isPrivate}
            control={<Radio color='primary' />}
            onChange={() => props.onChange(false)}
          />
        </Tooltip>
      </div>
    </React.Fragment>
  );
};

export default PrivateSharedSelector;
