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
| Run pipelines | Docker, running on this machine, or `--executor subprocess` |
| Use the UI | Node.js 24 or newer |
| Submit pipelines from Python | The `kfp` SDK |

## Use

`kfp-local` is not published yet. The project named `kfp-local` on PyPI today
is an unrelated one, and the released `kfp` SDK (2.17.0) has no `kfp local`
command. Until a release of both is out, install the two from the same
checkout:

```shell
python local/build.py                                   # needs Go, a C compiler and Node.js
pip install local/dist/kfp_local-*.whl ./sdk/python
kfp local ui
```

`kfp local` is the SDK's command, and `kfp-local` provides what it runs. The
package also installs a `kfp-local` command of its own, which does the same
and does not depend on the SDK's version: `kfp-local ui`.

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
| `kfp local gc` | Releases what finished runs still hold, if releasing it failed when they ended |

`kfp local ui` and `kfp local server` take `--executor`:

| Executor | How a task runs | Runs |
| --- | --- | --- |
| `docker` (default) | As a container of the component's image | Every component |
| `subprocess` | As a process on this machine, in a new virtual environment of the Python that runs `kfp local` | Lightweight Python components only; the image is ignored |

Stopping the server does not stop the tasks that are running. When it starts
again it continues their runs: with Docker it waits for the same containers,
with `subprocess` the interrupted tasks fail, because a process cannot be
picked up by another one.

`kfp local ui` and `kfp local server` take `--data-dir`. The default is
`$XDG_DATA_HOME/kfp-local`, or `~/.local/share/kfp-local`. `kfp local env` and
`kfp local gc` address the installation that is running, wherever its data is;
when several are running they need `--data-dir` to say which.

The servers stop with the command: on Ctrl+C, when it is terminated, and when
its terminal closes. If the command is killed instead, the servers keep
running; the next `kfp local ui` or `kfp local server` over the same data
directory stops them before it starts its own.

| In the data directory | Contents |
| --- | --- |
| `metadata.sqlite` | Pipelines, runs, tasks and artifact records |
| `artifacts/` | Artifacts and task logs |
| `runtime/` | Files of tasks that are running, and the workspaces of running runs |
| `logs/` | Logs of the API server and the UI server |

## Limits

- The server listens on `127.0.0.1` only and has no authentication. It runs
  the pipelines you submit with your own privileges.
- Recurring runs are not available.
- Settings that only mean something on Kubernetes, such as node selectors,
  Secrets and persistent volume claims, are rejected when a run is created.
  A pipeline workspace is provided as a directory; its size is not enforced.
- A failed run cannot be retried; create a new run.

## Build from source

The wheel contains a compiled API server and the built UI, so it is specific
to an operating system and CPU architecture. Building needs Go, a C compiler
and Node.js at the versions the repository pins.

```shell
python local/build.py            # writes local/dist/kfp_local-*.whl
pip install local/dist/kfp_local-*.whl ./sdk/python
```

## Develop

The Makefile runs an installation from the working tree. It keeps a virtual
environment, the built server and UI, and the installation's data in this
directory, all ignored by git.

```shell
make -C local ui          # builds what is missing, then starts the server and the UI
make -C local run         # from another terminal: submits a sample pipeline and waits for it
make -C local apiserver   # after a backend change; then restart
make -C local client      # after a frontend change; then restart and reload the tab
make -C local             # lists every task and variable
```

Useful variables: `EXECUTOR=subprocess`, `ARGS="--no-browser"`,
`PIPELINE=path/to/pipeline.yaml`. Building the UI needs the Node.js version in
`frontend/.nvmrc`; the Makefile takes it from [mise](https://mise.jdx.dev) when
another version is on `PATH`.

Without the Makefile, build only the payload and point an editable install at
it:

```shell
python local/build.py --payload-only /tmp/kfp-local-payload
pip install -e local -e sdk/python
KFP_LOCAL_PAYLOAD_DIR=/tmp/kfp-local-payload kfp local ui
```

A macOS wheel runs on macOS 13 and newer; set `MACOSX_DEPLOYMENT_TARGET` to
build for another version. A Linux wheel needs the glibc of the machine that
built it, or a newer one.

A data directory made by an earlier commit of this work can hold pending or
running runs that the worker no longer picks up: runs are now registered with
the runtime when they are created, and those were not. Submit them again, or
start from a new directory (`make clean-data`).

## Test

The tests run the launcher against stand-in servers, so they need neither a
payload nor Docker:

```shell
make -C local test
```
