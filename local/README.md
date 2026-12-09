# kfp-local

Run Kubeflow Pipelines on one machine, without Kubernetes.

`kfp-local` bundles the KFP API server and UI. Pipelines run as local Docker
containers; runs, artifacts and logs are kept in a local directory and survive
restarts. It implements
[KEP-15214](../proposals/15214-kfp-local/README.md).

This package is separate from `kfp.local` in the SDK, which runs components
inside your Python process without a server.

## Requirements

| To | You need |
| --- | --- |
| Run pipelines | Docker, running on this machine |
| Use the UI | Node.js 24 or newer |
| Submit pipelines from Python | The `kfp` SDK |

## Use

```shell
pip install kfp kfp-local
kfp local ui
```

`kfp local ui` starts the API server and the UI, prints their addresses and
opens the UI in a browser. It runs in the foreground; press Ctrl+C to stop.

Submit a pipeline from another terminal with the regular SDK:

```shell
eval "$(kfp local env)"
```

```python
from kfp import client

client.Client().create_run_from_pipeline_package('pipeline.yaml')
```

| Command | What it does |
| --- | --- |
| `kfp local ui` | Starts the API server and the UI |
| `kfp local server` | Starts the API server only; needs no Node.js |
| `kfp local env` | Prints `export` lines pointing the SDK at the running server |

Each command takes `--data-dir`. The default is `$XDG_DATA_HOME/kfp-local`, or
`~/.local/share/kfp-local`.

| In the data directory | Contents |
| --- | --- |
| `metadata.sqlite` | Pipelines, runs, tasks and artifact records |
| `artifacts/` | Artifacts and task logs |
| `runtime/` | Files of tasks that are running |
| `logs/` | Logs of the API server and the UI server |

## Limits

- The server listens on `127.0.0.1` only and has no authentication. It runs
  the pipelines you submit with your own privileges.
- Recurring runs are not available.
- Settings that only mean something on Kubernetes, such as node selectors,
  Secrets and persistent volume claims, are rejected when a run is created.

## Build from source

The wheel contains a compiled API server and the built UI, so it is specific
to an operating system and CPU architecture. Building needs Go, a C compiler
and Node.js at the versions the repository pins.

```shell
python local/build.py            # writes local/dist/kfp_local-*.whl
pip install local/dist/kfp_local-*.whl
```

For development, build only the payload and point an editable install at it:

```shell
python local/build.py --payload-only /tmp/kfp-local-payload
pip install -e local
KFP_LOCAL_PAYLOAD_DIR=/tmp/kfp-local-payload kfp-local ui
```

A macOS wheel runs on macOS 13 and newer; set `MACOSX_DEPLOYMENT_TARGET` to
build for another version. A Linux wheel needs the glibc of the machine that
built it, or a newer one.

## Test

The tests run the launcher against stand-in servers, so they need neither a
payload nor Docker:

```shell
pip install -e local pytest
pytest local
```
