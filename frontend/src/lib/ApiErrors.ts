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

import { ResponseError } from 'src/apisv2/pipeline';
import { errorToMessage } from 'src/lib/Utils';

/**
 * The generated v2 clients throw ResponseError with a generic message; the API server's reason
 * (for example a validation failure or a Kubernetes-store rejection) is in the response body.
 */
export async function apiErrorToMessage(error: unknown): Promise<string> {
  if (!(error instanceof ResponseError)) {
    return (await errorToMessage(error)) || 'Unknown error.';
  }
  const text = await error.response
    .clone()
    .text()
    .catch(() => '');
  let message = text;
  try {
    const body = JSON.parse(text);
    message = body?.message || body?.error || text;
  } catch {
    // Not JSON: show the body as is.
  }
  return message || `Request failed with HTTP ${error.response.status}.`;
}
