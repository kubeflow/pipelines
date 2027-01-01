# Run pipelines locally, without Kubernetes

`kfp local` runs the Kubeflow Pipelines API server and UI on your own machine
and executes pipelines there. There is no cluster to set up: runs execute as
Docker containers or as local processes, and runs, artifacts and logs are kept
in a directory. It is the same server and the same UI as on a cluster, so a
compiled pipeline and SDK code work unchanged; only the endpoint differs.

Use it to try Kubeflow Pipelines, to develop a pipeline, or to debug one before
it goes to a cluster.

```{note}
This is not `kfp.local`, the SDK module that runs components from your own
Python program, as subprocesses or Docker containers, with no server, UI or
run history. See {py:mod}`kfp.local` for that.
```

## Install

```shell
pip install "kfp[local]"
```

The `local` extra adds the server and the UI to the SDK, as a download of a
few tens of megabytes that is specific to your operating system and CPU. A
plain `pip install kfp` does not include it. pip shows the extra's package as
`kfp-local`; you never need to install it by name.

| To | You need |
| --- | --- |
| Run pipelines | Docker, running on this machine, or `--executor subprocess` |
| Use the UI | Node.js 24 or newer |
| Run `kfp local` | Python 3.11 or newer, on macOS 13 or newer, or on Linux with glibc 2.28 or newer |

On an older system, or on a Linux without glibc such as Alpine, pip finds no
version of `kfp-local` to install.

## Start

```shell
kfp local ui
```

```text
Starting Kubeflow Pipelines...
KFP UI:  http://127.0.0.1:3000
KFP API: http://127.0.0.1:3002
Data and logs: /home/me/.local/share/kfp-local
To use the SDK: kfp.Client(host='local')
Press Ctrl+C to stop.
```

The command opens the UI in your browser and runs in the foreground. Upload a
pipeline and create runs in the UI as you would on a cluster.

To submit from Python, give the client `local` as its host. It connects to the
installation that is running, on whatever ports that was started:

```python
from kfp import client

local = client.Client(host='local')
local.create_run_from_pipeline_package('pipeline.yaml')
```

The `kfp` command takes the same name, as in `kfp --endpoint local run list`.
When no installation is running, the client says how to start one. When
several are, it lists their addresses and you name one as the host instead.

Other tools read the address from the environment. `kfp local env` prints the
commands that set it, for a shell:

```shell
eval "$(kfp local env)"
```

Press Ctrl+C to stop. Runs, artifacts and logs stay in the data directory, and
`kfp local ui` shows them again the next time.

## Commands

| Command | What it does |
| --- | --- |
| `kfp local ui` | Starts the API server and the UI, and opens the UI in a browser |
| `kfp local server` | Starts the API server only; needs no Node.js |
| `kfp local env` | Prints shell commands that set the running server's address in the environment, for tools that are not given `host='local'` |
| `kfp local gc` | Releases what finished runs still hold, if releasing it failed when they ended |

`kfp local ui` and `kfp local server` take these options:

| Option | Meaning |
| --- | --- |
| `--executor`, `-e`: `docker` or `subprocess` | How tasks run; see below. The default is `docker` |
| `--data-dir` | Where the database, artifacts and logs are kept. The default is `$XDG_DATA_HOME/kfp-local`, or `~/.local/share/kfp-local` |
| `--api-port`, `--rpc-port` | Ports the API server listens on. Without them the defaults are used, or free ports when those are taken |

`kfp local ui` also takes:

| Option | Meaning |
| --- | --- |
| `--ui-port` | The port the UI listens on, chosen like the others |
| `--no-browser` | Do not open the UI in a browser |

`kfp local env` and `kfp local gc` address the installation that is running.
When several are running, name one with `--data-dir`.

## How tasks run

| Executor | How a task runs | What it can run |
| --- | --- | --- |
| `docker` (default) | As a container of the component's image | Every component |
| `subprocess` | As a process on this machine, in a new virtual environment of the Python that runs `kfp local` | Lightweight Python components only; the component's image is ignored |

With `subprocess` no Docker is needed. A pipeline that contains any other kind
of component is rejected when the run is created, with the reason. Because the
image is ignored, a component runs with your local Python version: packages it
pins for another version may not install.

A run stays with the executor that started it, and so does a cached result:
a task that ran under `subprocess` is run again under `docker`, not answered
from the cache, and so is one that ran under another version of Python. While runs are unfinished, the installation only starts with
the executor they belong to.

The **Logs** tab of a task shows its output while it runs. Python output is not
buffered, so what a component prints appears at once; set `PYTHONUNBUFFERED` to
an empty value on a task to buffer it. The same log can be followed from a
shell, with the IDs that the UI shows:

```shell
curl -N "$KF_PIPELINES_ENDPOINT/apis/v2/runs/RUN_ID/nodes/TASK_ID/log?follow=true"
```

Once the task has finished, its log is its `executor-logs` artifact.

## Use both executors

The executor is a setting of the installation, not of a run. To switch, let the
runs finish or terminate them, stop `kfp local`, and start it with the other
`--executor`. Pipelines, runs and artifacts are kept.

To have both at hand, run two installations, each with its own data directory
and UI port, in two terminals:

```shell
kfp local ui --ui-port 3000
kfp local ui --ui-port 3100 --executor subprocess --data-dir ~/kfp-subprocess
```

`local` is ambiguous while both are running, so choose one by the address of its
UI, which also accepts API requests:

```python
from kfp import client

docker = client.Client(host='http://127.0.0.1:3000')
subprocess = client.Client(host='http://127.0.0.1:3100')

docker.create_run_from_pipeline_package('pipeline.yaml')
subprocess.create_run_from_pipeline_package('pipeline.yaml')
```

The `kfp` command takes the address too, as in
`kfp --endpoint http://127.0.0.1:3100 run list`. To use one installation for
everything in a terminal, name its data directory:

```shell
eval "$(kfp local env --data-dir ~/kfp-subprocess)"
```

Each installation has a UI of its own, with its own pipelines and runs: upload a
pipeline to both to run it on both.

## What is in the data directory

| Path | Contents |
| --- | --- |
| `metadata.sqlite` | Pipelines, runs, tasks and artifact records |
| `artifacts/` | Artifacts and task logs |
| `runtime/` | Files of tasks that are running, and the workspaces of running runs |
| `logs/` | Logs of the API server and the UI server |
| `kfp-local.installation` | Marks the directory as one that `kfp local` set up |

To start over, release what the runs hold before you delete the directory. Only
the database in it knows which containers and processes belong to them.

1. Start `kfp local` over the directory if it is not running, also if it was
   killed: its servers may still be running, and the start stops them.
2. Let the runs finish, or terminate them in the UI.
3. Run `kfp local gc`, which releases what they may still hold. If it names runs
   that still hold resources, fix the reason it gives and run it again.
4. Stop `kfp local`, and delete the directory.

Use a different `--data-dir` to keep several installations apart; each can run
at the same time on its own ports.

The directory can hold other files as well, but none under the names above:
`kfp local` only sets up a directory that has none of them yet, so that what
it later treats as its own data was never somebody else's.

## Stopping and restarting

The servers stop with the command: on Ctrl+C, when it is terminated, and when
its terminal closes. Tasks that are running are not stopped with it. When you
start the command again it continues their runs: with Docker it waits for the
same containers, with `subprocess` an interrupted task fails, because a
process cannot be picked up by another one.

If the command is killed instead, its servers keep running. The next `kfp
local ui` or `kfp local server` over the same data directory stops them before
it starts its own. Only one installation can run over a data directory at a
time. A server over the same data that `kfp local` did not start, such as one
you started by hand, is never stopped: the command refuses to start and names
its process.

## Differences from a cluster

- The server listens on `127.0.0.1` only and has no authentication. It runs
  the pipelines you submit with your own privileges. From a browser it takes
  requests from the pages of its own UI only, not from other applications on
  the machine.
- Settings that only mean something on Kubernetes, such as node selectors,
  Secrets, persistent volume claims and accelerators, are rejected when a run
  is created, with every task that uses them named. Nothing is silently
  ignored.
- A pipeline workspace is provided as a directory. Its size is not enforced.
- Recurring runs are not available, and a failed run cannot be retried: create
  a new run. The UI disables both and says why.
- `set_retry()` without a `policy` retries a task when the runtime could not
  run it, such as an image that could not be pulled, and not when the
  component itself fails. That is the default of a cluster installed from the
  bundled manifests too. Pass `policy='OnFailure'` or `'Always'` to retry a
  component that fails.
- The time `set_retry()` allows for retries, `backoff_max_duration`, is
  counted from when a task's first attempt starts, as on a cluster, and not
  from the time the task waited for a free slot before. A retry that would
  start after it is not made, also when it waited for a slot until then. A
  retry that started in time runs to its end; a cluster ends it when the
  time is over.
- An experiment cannot be deleted while one of its runs is pending, running
  or being stopped. Wait for the runs or terminate them first.
- The UI does not use a cluster, also not the one that your kubeconfig
  selects. What it reads from a cluster elsewhere, such as the details of a
  pod and TensorBoard viewers, is not available, and it says so.

## Troubleshooting

`Running Kubeflow Pipelines locally needs the server and the UI`
: The SDK is installed without the extra. Run `pip install "kfp[local]"`.

`does not work with this version of kfp`
: The SDK and the server are of different versions. They are released
  together: run `pip install --upgrade "kfp[local]"`.

`the Docker daemon is not reachable`
: Start Docker, or use `--executor subprocess` for pipelines of lightweight
  Python components.

`The UI needs Node.js`
: Install Node.js 24 or newer, or run `kfp local server` and use the SDK
  without the UI.

`was not set up by "kfp local" and already holds ...`
: The data directory contains `logs`, `artifacts`, `runtime`, a
  `metadata.sqlite` or an `instance.json` that `kfp local` did not create.
  Use an empty directory, or another `--data-dir`.

`unfinished runs were started with another executor`
: The installation was stopped while runs were in flight, and is now started
  with the other `--executor`. Nothing was changed. Start it with the
  executor the message names, let the runs finish or terminate them, stop
  it, and then start it with the executor you want.

`A local installation is already running over ...`
: Another `kfp local` uses the same data directory. Stop it, or pass a
  different `--data-dir`.

`Pipelines are already being executed over ...`
: A server that `kfp local` has no record of starting uses the same database.
  The message names its process. Stop it yourself, or pass a different
  `--data-dir`.

A run is refused with `the KFP runtime does not support this pipeline yet`
: The message lists the tasks and the features they use that need Kubernetes.
  Run the pipeline on a cluster, or remove those settings for local runs.
