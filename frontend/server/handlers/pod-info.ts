// Copyright 2020 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import { Handler } from 'express';
import * as k8sHelper from '../k8s-helper.js';
import { AuthorizeResourcesEnum, AuthorizeVerbEnum } from '../src/generated/apisv2/auth/index.js';
import { AuthorizeFn } from '../helpers/auth.js';

function decodePodQueryParams(
  podname: unknown,
  podnamespace: unknown,
): [string, string] | null {
  try {
    return [decodeURIComponent(podname as string), decodeURIComponent(podnamespace as string)];
  } catch {
    return null;
  }
}

/**
 * Get pod info handlers.
 */
export function getPodInfoHandlers(authorizeFn: AuthorizeFn) {
  const podInfoHandler: Handler = async (req, res) => {
    const { podname, podnamespace } = req.query;
    if (!podname) {
      // 422 status code "Unprocessable entity", refer to https://stackoverflow.com/a/42171674
      res.status(422).type('text/plain').send('podname argument is required');
      return;
    }
    if (!podnamespace) {
      res.status(422).type('text/plain').send('podnamespace argument is required');
      return;
    }

    // Check access to namespace
    try {
      const authError = await authorizeFn(
        {
          verb: AuthorizeVerbEnum.GET,
          resources: AuthorizeResourcesEnum.VIEWERS,
          namespace: podnamespace as string,
        },
        req,
      );
      if (authError) {
        res.status(403).type('text/plain').send('Access denied to namespace');
        return;
      }
    } catch (error) {
      console.error('Authorization error:', error);
      res.status(500).type('text/plain').send('Authorization check failed');
      return;
    }

    const decoded = decodePodQueryParams(podname, podnamespace);
    if (!decoded) {
      res.status(400).type('text/plain').send('Invalid URL-encoded podname or podnamespace');
      return;
    }
    const [podName, podNamespace] = decoded;

    const [pod, err] = await k8sHelper.getPod(podName, podNamespace);
    if (err) {
      const { message, additionalInfo } = err;
      console.error(message, additionalInfo);
      res.status(500).type('text/plain').send(message);
      return;
    }
    res.status(200).json(pod);
  };

  const podEventsHandler: Handler = async (req, res) => {
    const { podname, podnamespace } = req.query;
    if (!podname) {
      res.status(422).type('text/plain').send('podname argument is required');
      return;
    }
    if (!podnamespace) {
      res.status(422).type('text/plain').send('podnamespace argument is required');
      return;
    }

    // Check access to namespace
    try {
      const authError = await authorizeFn(
        {
          verb: AuthorizeVerbEnum.GET,
          resources: AuthorizeResourcesEnum.VIEWERS,
          namespace: podnamespace as string,
        },
        req,
      );
      if (authError) {
        res.status(403).type('text/plain').send('Access denied to namespace');
        return;
      }
    } catch (error) {
      console.error('Authorization error:', error);
      res.status(500).type('text/plain').send('Authorization check failed');
      return;
    }

    const decoded = decodePodQueryParams(podname, podnamespace);
    if (!decoded) {
      res.status(400).type('text/plain').send('Invalid URL-encoded podname or podnamespace');
      return;
    }
    const [podName, podNamespace] = decoded;

    const [eventList, err] = await k8sHelper.listPodEvents(podName, podNamespace);
    if (err) {
      const { message, additionalInfo } = err;
      console.error(message, additionalInfo);
      res.status(500).type('text/plain').send(message);
      return;
    }
    res.status(200).json(eventList);
  };

  return { podInfoHandler, podEventsHandler };
}
