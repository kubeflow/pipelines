# Run the frontend and backend locally

Use this setup to edit the Go API server and React UI in the same checkout.
Kind provides MySQL and SeaweedFS. The browser talks to Vite on port 3003,
which forwards API requests through the Node server on 3001 to Go on 8888.

Install the [frontend prerequisites](../README.md#prerequisites) and the Go
version in [go.mod](../../go.mod). Start each terminal at the repository root
with the same kubeconfig. Leave each process running as you open the next terminal.

## Terminal 1 — Create the cluster and forward MySQL

```bash
make -C backend dev-kind-cluster
kubectl -n kubeflow port-forward svc/mysql 13306:3306
```

The Make target switches your current context to `kind-dev-pipelines-api`.
Use the port-forward because network policies can block direct host access to
MySQL on port 3306 even when the pod is ready.

## Terminal 2 — Start the API server

```bash
POD_NAMESPACE=kubeflow \
DBCONFIG_MYSQLCONFIG_HOST=127.0.0.1 DBCONFIG_MYSQLCONFIG_PORT=13306 \
OBJECTSTORECONFIG_HOST=127.0.0.1 OBJECTSTORECONFIG_PORT=9000 \
go run ./backend/src/apiserver --config "$PWD/backend/src/apiserver/config" -logtostderr=true
```

The in-cluster `ml-pipeline` deployment intentionally has zero replicas.
The persistence agent and scheduled workflow controller can stay in
`Init:0/1` until they can reach the local API server.

## Terminal 3 — Build and serve the UI

Wait for the first command to return JSON (possibly `{}` on a new cluster).

```bash
curl -fsS http://127.0.0.1:8888/apis/v2/pipelines
cd frontend
npm ci
npm --prefix server run build
npm run build
FRONTEND_SERVER_LISTEN_HOST=127.0.0.1 \
ML_PIPELINE_SERVICE_HOST=127.0.0.1 ML_PIPELINE_SERVICE_PORT=8888 \
MINIO_HOST=127.0.0.1 MINIO_NAMESPACE= \
node server/dist/server.js build 3001
```

Open [the built UI](http://127.0.0.1:3001/#/pipelines). This server connects
directly to Go. Skip `npm run start:proxy-and-server` here because it tries
to port-forward to an in-cluster API pod.

## Terminal 4 — Start Vite for live edits

Kind reserves port 3000 even if you scale down the in-cluster UI.

```bash
cd frontend
npm run start -- --port 3003 --strictPort
```

Open [Pipelines in Vite](http://localhost:3003/#/pipelines). To check the
whole path, run this once from the repository root in another terminal.
It creates a pipeline in the development database.

```bash
curl -fsS -F 'uploadfile=@test_data/sdk_compiled_pipelines/valid/hello_world.yaml' \
  'http://localhost:3003/apis/v2/pipelines/upload?name=local-dev-check'
curl -fsS http://127.0.0.1:8888/apis/v2/pipelines
```

Refresh the page and look for `local-dev-check` in both the UI and the API response.

## Troubleshooting

- If listing pipelines fails, request `/apis/v2/pipelines` on the Go, Node and
  Vite URLs in that order. If Go returns 404, check that you started the API
  from the same checkout as the UI. If only Node fails, check its
  `ML_PIPELINE_SERVICE_HOST` and `ML_PIPELINE_SERVICE_PORT`.
- A failing `ml-pipeline-ui-signing-key-init` job can prevent the in-cluster
  UI from starting. Neither local UI URL depends on that deployment.
- If the controllers still wait after the API responds locally, the
  [macOS overlay](../../manifests/kustomize/env/dev-kind/macOS/base/forward-local-api-endpoint.yaml)
  assumes Docker Desktop's host address. On OrbStack, check the address
  from the Kind node and verify it reaches Go.

  ```bash
  HOST_IP=$(docker exec dev-pipelines-api-control-plane getent ahostsv4 host.docker.internal | awk 'NR==1 {print $1}')
  echo "$HOST_IP"
  docker exec dev-pipelines-api-control-plane curl -fsS http://host.docker.internal:8888/apis/v2/pipelines
  ```

  If the request succeeds and the displayed IPv4 address differs from
  `192.168.65.254`, update the development cluster's endpoint in the same shell.

  ```bash
  kubectl --context kind-dev-pipelines-api -n kubeflow patch endpoints ml-pipeline --type=json \
    -p="[{\"op\":\"replace\",\"path\":\"/subsets/0/addresses/0/ip\",\"value\":\"$HOST_IP\"}]"
  kubectl -n kubeflow get pods
  ```

Stop the local processes with Ctrl+C. When you no longer need the cluster
or its data, [delete the cluster](../../backend/README.md#deleting-the-kind-cluster).
