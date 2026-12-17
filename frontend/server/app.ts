// Copyright 2019 The Kubeflow Authors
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
import path from 'path';
import { fileURLToPath } from 'url';
import express, { Application, static as StaticHandler } from 'express';
import { createProxyMiddleware } from 'http-proxy-middleware';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

import { UIConfigs, legacyApiVersion2Prefix } from './configs.js';
import { isLoopbackHost, loopbackHostOnly } from './helpers/loopback.js';
import { needsClusterMessage, setKubernetesDisabled } from './helpers/kubernetes-mode.js';
import { getAddress } from './utils.js';
import { getBuildMetadata, getHealthzEndpoint, getHealthzHandler } from './handlers/healthz.js';
import {
  getArtifactsHandler,
  getArtifactsProxyHandler,
  getArtifactServiceGetter,
  getArtifactsAuthMiddleware,
  getArtifactsRateLimiter,
} from './handlers/artifacts.js';
import { getTensorboardHandlers } from './handlers/tensorboard.js';
import { getArtifactPreviewHandler } from './handlers/artifact-preview.js';
import { getAuthorizeFn } from './helpers/auth.js';
import { getPodLogsHandler } from './handlers/pod-logs.js';
import { getPodInfoHandlers } from './handlers/pod-info.js';
import { getClusterNameHandler, getProjectIdHandler } from './handlers/gke-metadata.js';
import { getIndexHTMLHandler } from './handlers/index-html.js';

import { IncomingMessage, Server } from 'http';
import { HACK_FIX_HPM_PARTIAL_RESPONSE_HEADERS } from './consts.js';
import registerTensorboardProxy from './handlers/tensorboard-proxy.js';

function hardenPodLogsProxyResponse(proxyRes: IncomingMessage): void {
  proxyRes.headers['cache-control'] = 'private, no-store';
  proxyRes.headers['x-content-type-options'] = 'nosniff';
  proxyRes.headers['content-disposition'] = 'attachment';
  proxyRes.headers['content-type'] = 'text/plain; charset=utf-8';
}

const hardenPodLogsProxyRequest: express.Handler = (_req, res, next) => {
  res.setHeader('Cache-Control', 'private, no-store');
  res.setHeader('X-Content-Type-Options', 'nosniff');
  res.setHeader('Content-Disposition', 'attachment');
  res.type('text/plain');
  next();
};

/**
 * Answers for a route that is there to ask a cluster, on a server that runs without
 * one. 501: the server lacks what the request needs, whatever the request names.
 */
function needsCluster(what: string): express.Handler {
  return (_req, res) => {
    res.status(501).type('text/plain').send(needsClusterMessage(what));
  };
}

function getRegisterHandler(app: Application, basePath: string) {
  return (
    func: (name: string | string[], handler: express.Handler) => express.Application,
    route: string,
    handler: express.Handler,
  ) => {
    func.call(app, route, handler);
    return func.call(app, `${basePath}${route}`, handler);
  };
}

/**
 * Rejects the Report APIs, which are only for in-cluster components. Express matches routes on
 * the encoded path, so this decodes the path before checking it. Internal routes are matched on
 * each decoded segment, and also on the fully decoded path, because the API server decodes the
 * whole path before routing and an encoded slash becomes a separator there.
 */
function getInternalApiGuard(basePath: string, apiPrefix: string): express.Handler {
  const internalRoutes = ['workflows', 'scheduledworkflows'].map((name) => [
    ...apiPrefix.toLowerCase().split('/'),
    name,
  ]);
  const isInternal = (segments: string[]) => {
    const lower = segments.map((segment) => segment.toLowerCase());
    return internalRoutes.some((route) => route.every((segment, i) => lower[i] === segment));
  };

  return (req, res, next) => {
    let rawPath = req.path;
    if (basePath && rawPath.toLowerCase().startsWith(`${basePath.toLowerCase()}/`)) {
      rawPath = rawPath.slice(basePath.length);
    }
    if (!rawPath.toLowerCase().startsWith('/apis/')) {
      next();
      return;
    }

    let segments: string[];
    try {
      segments = rawPath
        .split('/')
        .slice(1)
        .map((segment) => decodeURIComponent(segment));
    } catch {
      res.status(400).type('text/plain').send('Invalid API path.');
      return;
    }
    const routedSegments = segments.join('/').split('/');
    // The API server's router rewrites these paths before dispatch, so no handler sees them as sent.
    const isAmbiguous = routedSegments.some(
      (segment, i) =>
        segment === '.' || segment === '..' || (segment === '' && i < routedSegments.length - 1),
    );
    if (isAmbiguous) {
      res.status(400).type('text/plain').send('Invalid API path.');
      return;
    }

    if (isInternal(segments) || isInternal(routedSegments)) {
      res.status(403).type('text/plain').send('This endpoint is for internal use only.');
      return;
    }
    next();
  };
}

/**
 * UIServer wraps around a express application to:
 * - proxy requests to ml-pipeline api server
 * - retrieve artifacts from the various backend
 * - create and retrieve new viewer instances
 * - serve static front-end resources (i.e. react app)
 */
export class UIServer {
  app: Application;
  httpServer?: Server;
  private closePromise?: Promise<void>;

  constructor(public readonly options: UIConfigs) {
    this.app = createUIServer(options);
  }

  /**
   * Starts the http server.
   * @param port optionally overwrite the provided port to listen to.
   */
  start(port?: number | string) {
    if (this.closePromise) {
      throw new Error('UIServer is closing.');
    }
    if (this.httpServer) {
      throw new Error('UIServer already started.');
    }
    port = port ?? this.options.server.port;
    const host = this.options.server.listenHost;
    const onListening = () => {
      console.log(`Server listening at http://${host ?? 'localhost'}:${port}`);
    };
    this.httpServer = host
      ? this.app.listen(Number(port), host, onListening)
      : this.app.listen(port, onListening);
    return this.httpServer;
  }

  /**
   * Stops the http server.
   */
  async close() {
    if (this.closePromise) {
      await this.closePromise;
      return this;
    }

    const server = this.httpServer;
    if (!server) {
      return this;
    }

    this.closePromise = new Promise<void>((resolve, reject) => {
      server.close((err) => {
        const errorCode = (err as NodeJS.ErrnoException | undefined)?.code;
        if (err && errorCode !== 'ERR_SERVER_NOT_RUNNING') {
          reject(err);
          return;
        }
        if (this.httpServer === server) {
          this.httpServer = undefined;
        }
        resolve();
      });
    }).finally(() => {
      this.closePromise = undefined;
    });

    await this.closePromise;
    return this;
  }
}

function createUIServer(options: UIConfigs) {
  const currDir = path.resolve(__dirname);
  const basePath = options.server.basePath;
  const apiVersion2Prefix = options.server.apiVersion2Prefix;
  const apiServerAddress = getAddress(options.pipeline);

  // A server without a cluster asks none for anything, whatever route is taken.
  const withoutCluster = options.kubernetes?.disabled === true;
  setKubernetesDisabled(withoutCluster);

  const app: Application = express();
  const registerHandler = getRegisterHandler(app, basePath);

  /** log to stdout */
  app.use((req, res, next) => {
    console.info(req.method + ' ' + req.originalUrl);
    next();
  });

  // A server confined to this machine also refuses requests that reach it under
  // another name.
  if (isLoopbackHost(options.server.listenHost)) {
    app.use(loopbackHostOnly);
  }

  // Normalize legacy API paths before health, deny-list, and proxy handlers.
  // Rewriting only req.url preserves the method, stream, headers, query, and
  // originalUrl for logging; no client-visible redirect is necessary.
  app.use((req, _res, next) => {
    for (const prefix of ['', basePath]) {
      const legacy = `${prefix}/${legacyApiVersion2Prefix}`;
      if (
        req.url === legacy ||
        req.url.startsWith(`${legacy}/`) ||
        req.url.startsWith(`${legacy}?`)
      ) {
        req.url = `${prefix}/${apiVersion2Prefix}${req.url.slice(legacy.length)}`;
        break;
      }
    }
    next();
  });

  /** Healthz */
  registerHandler(
    app.get,
    `/${apiVersion2Prefix}/healthz`,
    getHealthzHandler({
      healthzEndpoint: getHealthzEndpoint(apiServerAddress, apiVersion2Prefix),
      healthzStats: getBuildMetadata(currDir),
    }),
  );

  /** Authorize function - created early so it can be used by artifact handlers */
  const authorizeFn = getAuthorizeFn(options.auth, { apiServerAddress });
  const artifactsRateLimiter = getArtifactsRateLimiter({
    authEnabled: options.auth.enabled,
    kubeflowUserIdHeader: options.auth.kubeflowUserIdHeader,
    disabled: options.artifacts.rateLimitDisabled,
  });

  /**
   * Artifact Authorization Middleware
   * Security fix for https://github.com/kubeflow/pipelines/issues/9889
   * This middleware authorizes namespace access and checks artifact metadata/path consistency.
   * A metadata match is not an independent grant to bytes accessible with shared credentials.
   */
  const artifactsAuthMiddleware = getArtifactsAuthMiddleware(
    authorizeFn,
    options.auth.enabled,
    options.auth.kubeflowUserIdHeader,
    apiServerAddress,
    options.artifacts.proxy.enabled,
  );

  app.get(
    ['/artifacts/:artifactId/preview', `${basePath}/artifacts/:artifactId/preview`],
    artifactsRateLimiter,
    getArtifactPreviewHandler(options, apiServerAddress, authorizeFn),
  );

  /** Artifact */
  // Authorization middleware runs once on the catch-all /artifacts/* route,
  // protecting all artifact endpoints. When proxy is disabled, the proxy
  // handler calls next() and falls through to the specific handler below.
  // Security fix for https://github.com/kubeflow/pipelines/issues/9889

  // Proxy handler (checked first — if enabled, proxies to namespaced artifact service)
  app.get(
    '/artifacts/*',
    artifactsRateLimiter,
    artifactsAuthMiddleware,
    getArtifactsProxyHandler({
      enabled: options.artifacts.proxy.enabled,
      allowedDomain: options.artifacts.allowedDomain,
      namespacedServiceGetter: getArtifactServiceGetter(options.artifacts.proxy),
    }),
  );
  app.get(
    `${basePath}/artifacts/*`,
    artifactsRateLimiter,
    artifactsAuthMiddleware,
    getArtifactsProxyHandler({
      enabled: options.artifacts.proxy.enabled,
      allowedDomain: options.artifacts.allowedDomain,
      namespacedServiceGetter: getArtifactServiceGetter(options.artifacts.proxy),
    }),
  );

  // /artifacts/get endpoint tries to extract the artifact to return pure text content
  app.get(
    '/artifacts/get',
    getArtifactsHandler({
      artifactsConfigs: options.artifacts,
      useParameter: false,
      tryExtract: true,
      options: options,
    }),
  );
  app.get(
    `${basePath}/artifacts/get`,
    getArtifactsHandler({
      artifactsConfigs: options.artifacts,
      useParameter: false,
      tryExtract: true,
      options: options,
    }),
  );

  // /artifacts/:source/:bucket/* endpoint downloads the artifact as is
  app.get(
    '/artifacts/:source/:bucket/*',
    getArtifactsHandler({
      artifactsConfigs: options.artifacts,
      useParameter: true,
      tryExtract: false,
      options: options,
    }),
  );
  app.get(
    `${basePath}/artifacts/:source/:bucket/*`,
    getArtifactsHandler({
      artifactsConfigs: options.artifacts,
      useParameter: true,
      tryExtract: false,
      options: options,
    }),
  );

  /** Tensorboard viewer */
  if (withoutCluster) {
    // A viewer is a pod of a cluster, and the proxy leads to it.
    registerHandler(app.all, '/apps/tensorboard', needsCluster('TensorBoard needs'));
    registerHandler(app.all, '/apps/tensorboard/*', needsCluster('TensorBoard needs'));
  } else {
    const {
      get: tensorboardGetHandler,
      create: tensorboardCreateHandler,
      delete: tensorboardDeleteHandler,
    } = getTensorboardHandlers(
      options.viewer.tensorboard,
      authorizeFn,
      // Standalone artifact/experiment records have no tenant namespace.
      // Authenticated requests must always name a namespace explicitly.
      options.auth.enabled ? undefined : options.server.serverNamespace,
    );
    registerHandler(app.get, '/apps/tensorboard', tensorboardGetHandler);
    registerHandler(app.delete, '/apps/tensorboard', tensorboardDeleteHandler);
    registerHandler(app.post, '/apps/tensorboard', tensorboardCreateHandler);
    registerTensorboardProxy(app, basePath, options.viewer.tensorboard, authorizeFn);
  }

  /** Both log paths authorize the run; direct archive reads also enforce storage ownership. */
  if (options.artifacts.streamLogsFromServerApi) {
    app.all(
      ['/k8s/pod/logs', `${basePath}/k8s/pod/logs`],
      hardenPodLogsProxyRequest,
      (req, res, next) => {
        for (const key of ['runid', 'podname']) {
          const value = req.query[key];
          if (
            typeof value !== 'string' ||
            !value ||
            value === '.' ||
            value === '..' ||
            value.includes('/')
          ) {
            res.status(400).send(`${key} must be a non-empty path segment`);
            return;
          }
        }
        next();
      },
      createProxyMiddleware({
        changeOrigin: true,
        on: {
          proxyReq: (proxyReq) => {
            console.log('Proxied log request: ', proxyReq.path);
          },
          proxyRes: hardenPodLogsProxyResponse,
        },
        headers: HACK_FIX_HPM_PARTIAL_RESPONSE_HEADERS,
        pathRewrite: (pathStr: string, req: any) => {
          /** Argo nodeId is just POD name */
          const nodeId = encodeURIComponent(req.query.podname as string);
          const runId = encodeURIComponent(req.query.runid as string);
          return `/${apiVersion2Prefix}/runs/${runId}/nodes/${nodeId}/log`;
        },
        target: apiServerAddress,
      }),
    );
  } else if (!withoutCluster) {
    registerHandler(
      app.get,
      '/k8s/pod/logs',
      getPodLogsHandler(
        options.argo,
        options.artifacts,
        options.pod.logContainerName,
        authorizeFn,
        options.auth.enabled,
        apiServerAddress,
        apiVersion2Prefix,
      ),
    );
  }

  /** Pod info */
  if (withoutCluster) {
    // Everything under /k8s that the API server does not answer, see above, is read
    // from a cluster: a pod, its events, its log, the Workflow that archived the log.
    registerHandler(app.all, '/k8s/*', needsCluster('Information about pods needs'));
  } else {
    const { podInfoHandler, podEventsHandler } = getPodInfoHandlers(authorizeFn);
    registerHandler(app.get, '/k8s/pod', podInfoHandler);
    registerHandler(app.get, '/k8s/pod/events', podEventsHandler);
  }

  /** Cluster metadata (GKE only) */
  registerHandler(app.get, '/system/cluster-name', getClusterNameHandler(options.gkeMetadata));
  registerHandler(app.get, '/system/project-id', getProjectIdHandler(options.gkeMetadata));

  const deprecatedProxyRoutes = [
    `/${apiVersion2Prefix}/_proxy/*`,
    `${basePath}/${apiVersion2Prefix}/_proxy/*`,
  ];

  app.all(deprecatedProxyRoutes, (_req, res) => {
    res.status(410).send('The generic /_proxy/ endpoint is deprecated and no longer supported.');
  });

  // Runs after the legacy v2beta1 rewrite above, so it only needs the canonical prefix.
  app.use(getInternalApiGuard(basePath, apiVersion2Prefix));

  /** Proxy to ml-pipeline api server */
  app.all(
    `/${apiVersion2Prefix}/*`,
    createProxyMiddleware({
      changeOrigin: true,
      on: {
        proxyReq: (proxyReq) => {
          console.log('Proxied request: ', proxyReq.path);
        },
      },
      headers: HACK_FIX_HPM_PARTIAL_RESPONSE_HEADERS,
      target: apiServerAddress,
    }),
  );

  app.all(
    `${basePath}/${apiVersion2Prefix}/*`,
    createProxyMiddleware({
      changeOrigin: true,
      on: {
        proxyReq: (proxyReq) => {
          console.log('Proxied request: ', proxyReq.path);
        },
      },
      headers: HACK_FIX_HPM_PARTIAL_RESPONSE_HEADERS,
      pathRewrite: (pathStr) =>
        pathStr.startsWith(basePath) ? pathStr.substr(basePath.length, pathStr.length) : pathStr,
      target: apiServerAddress,
    }),
  );

  /**
   * Modify index.html.
   * These pathes can be matched by static handler. Putting them before it to
   * override behavior for index html.
   */
  const indexHtmlHandler = getIndexHTMLHandler(options.server);
  registerHandler(app.get, '/', indexHtmlHandler);
  registerHandler(app.get, '/index.html', indexHtmlHandler);

  /** Static resource (i.e. react app) */
  app.use(basePath, StaticHandler(options.server.staticDir));
  app.use(StaticHandler(options.server.staticDir));

  return app;
}
