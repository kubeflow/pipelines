// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import { createServer } from 'node:http';
import { once } from 'node:events';
import { writeFileSync } from 'node:fs';

const [api, storage, tmp, mode, reader] = process.argv.slice(2);
const proxy = reader === 'api';
let deniedReads = 0;
const denied = createServer((req, res) => {
  deniedReads++;
  res.writeHead(403).end();
}).listen(0, '127.0.0.1');
await once(denied, 'listening');
const port = String(denied.address().port);
if (proxy) {
  // The Kubernetes client loads its config during import.
  process.env.KUBECONFIG = tmp + '/denied';
  writeFileSync(
    process.env.KUBECONFIG,
    JSON.stringify({
      apiVersion: 'v1',
      kind: 'Config',
      'current-context': 'test',
      contexts: [{ name: 'test', context: { cluster: 'test', user: 'test' } }],
      clusters: [{ name: 'test', cluster: { server: 'http://127.0.0.1:' + port } }],
      users: [{ name: 'test', user: {} }],
    }),
  );
}
const { loadConfigs } = await import('../../../frontend/server/dist/configs.js');
const { UIServer } = await import('../../../frontend/server/dist/app.js');
const ui = new UIServer(
  loadConfigs(['node', 'server', tmp + '/static', '0'], {
    ML_PIPELINE_SERVICE_HOST: '127.0.0.1',
    ML_PIPELINE_SERVICE_PORT: api,
    ENABLE_AUTHZ: String(mode === 'multi'),
    DEPLOYMENT: mode === 'multi' ? 'KUBEFLOW' : '',
    ARGO_ARCHIVE_LOGS: 'true',
    STREAM_LOGS_FROM_SERVER_API: String(proxy),
    MINIO_HOST: '127.0.0.1',
    MINIO_NAMESPACE: '',
    MINIO_PORT: proxy ? port : storage,
    ...(proxy && { MINIO_ACCESS_KEY: '', MINIO_SECRET_KEY: '' }),
  }),
);
const server = createServer(ui.app).listen(0, '127.0.0.1');
await once(server, 'listening');
process.send({ port: server.address().port });
process.on('disconnect', () => process.exit());
process.on('message', () => {
  server.getConnections((err, connections) => {
    process.send({
      deniedReads,
      connections,
      rss: process.memoryUsage.rss(),
      cpu: process.cpuUsage(),
    });
  });
});
