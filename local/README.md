# kfp-local

The package behind `kfp local`: the Kubeflow Pipelines API server and UI for
one machine, without Kubernetes, and the launcher that starts them. It
implements [KEP-15214](../proposals/15214-kfp-local/README.md).

Users install it through the SDK's `local` extra and never by name:

```shell
pip install "kfp[local]"
kfp local ui
```

The 1.x releases of `kfp-local` on PyPI come from an earlier, unrelated project
for the v1 SDK, whose owner handed the name over. This package starts at the
SDK's version; `kfp local` refuses to drive an installed 1.x and says how to
install the matching package.

**How to use it is documented with the rest of Kubeflow Pipelines, in
[Run pipelines locally](../docs/user-guides/run-locally.md).** This file is
for working on the package.

## How it fits together

| Piece | Where | What it is |
| --- | --- | --- |
| `kfp local` | `sdk/python/kfp/cli/local.py` | The SDK's command. It forwards to this package and says how to install it when it is missing |
| `local` extra | `sdk/python/pyproject.toml` | `kfp-local==<SDK version>`; nothing else installs this package |
| Launcher | `local/src/kfp_local` | Starts and supervises the API server and the UI server |
| Payload | built into the wheel | The compiled API server and the built UI |

The SDK and this package are released together under one version and pin each
other exactly; `tests/packaging_test.py` fails when the numbers drift apart.
The package is a member of the repository's uv workspace, which is how the
extra resolves in a checkout before anything is published.

## Local development

Everything below runs from a checkout. The Makefile in this directory builds
what is missing and keeps all of it inside `local/`, ignored by git:

| Directory | Contents |
| --- | --- |
| `local/.venv/` | A virtual environment with this package and the SDK, both installed editable |
| `local/.payload/` | The compiled API server and the built UI |
| `local/.data/` | The installation's database, artifacts and logs |

### What you need

| Tool | Version | For |
| --- | --- | --- |
| [uv](https://docs.astral.sh/uv/) | any recent | Creating the virtual environment |
| Go | the `toolchain` line in `go.mod` | Compiling the API server |
| A C compiler | any | The API server's SQLite driver uses cgo |
| Node.js | exactly the version in `frontend/.nvmrc` | Building the UI. If another version is on `PATH`, the Makefile takes this one from [mise](https://mise.jdx.dev) when mise is installed |
| Docker | running | The default executor, and the backend and end-to-end tests. Not needed with `EXECUTOR=subprocess` |

### Start it

```shell
make -C local ui
```

The first run creates the virtual environment and builds the API server and
the UI, which takes a few minutes; later runs start in seconds. It prints the
addresses and opens the UI in a browser. Press Ctrl+C to stop.

In another terminal, submit a pipeline and wait for it:

```shell
make -C local run                                   # a sample pipeline
make -C local run PIPELINE=path/to/pipeline.yaml ARGUMENTS='{"name": "world"}'
```

Or use the SDK or the `kfp` command line against it. Given `local` as the
host, both find the installation that is running:

```shell
local/.venv/bin/python my_script.py                 # with kfp.client.Client(host='local')
local/.venv/bin/kfp --endpoint local run list
eval "$(make -s -C local env)"                      # sets KF_PIPELINES_ENDPOINT, for anything else
```

`make -C local` lists every task. The variables that matter most:

| Variable | Default | Meaning |
| --- | --- | --- |
| `EXECUTOR` | `docker` | `subprocess` runs lightweight Python components without Docker |
| `ARGS` | empty | Extra arguments for `kfp local ui` and `kfp local server`, such as `ARGS="--no-browser --ui-port 8080"` |
| `DATA_DIR` | `local/.data` | Use another one to keep a second installation apart |
| `PIPELINE`, `ARGUMENTS` | a sample pipeline, `{}` | What `make run` submits |

`make -C local server` starts the API server without the UI and needs no
Node.js at run time.

### Change something and see it

What to rebuild depends on what you changed. Restart `make -C local ui`
afterwards in every case; the UI server also reads the page once at start, so
reload the browser tab too.

| You changed | Run | Takes |
| --- | --- | --- |
| The backend (`backend/`) | `make -C local apiserver` | Under a minute |
| The browser application (`frontend/src`) | `make -C local client` | About a minute |
| The UI server (`frontend/server`) | `make -C local payload` | A few minutes; rebuilds everything |
| The launcher (`local/src/kfp_local`) | nothing | It is installed editable |
| The SDK (`sdk/python`) | nothing | It is installed editable |
| `local/pyproject.toml` or the SDK's | `make -C local venv` | Seconds |

Runs that were executing when you stopped the server continue when it starts
again. With the Docker executor a task that was running goes on in its
container and the new server waits for it, so a backend change can be tried on
a run that is under way. With `EXECUTOR=subprocess` a task that was running is
ended and fails, unless its retry policy lets it run again: a process cannot
be picked up by another server.

Stop a launcher from an older build of this branch before you update, and
stop by hand any servers that such a launcher left running when it was killed
(`instance.json` in the data directory has their process IDs). How a server
that was left running is recognized has changed between builds, by its start
time as it is read in UTC among other things, so a newer launcher can take a
server of an older one for a process that is not its own and leave it running.

### Look at what happened

| What | Where |
| --- | --- |
| API server log, including the worker | `local/.data/logs/apiserver.log` |
| UI server log | `local/.data/logs/ui.log` |
| A task's log and artifacts | `local/.data/artifacts/`, and in the UI |
| Files of tasks that are running | `local/.data/runtime/staging/` |
| The database | `local/.data/metadata.sqlite`; open it with `sqlite3`, and close it again before `make -C local clean-data` |
| The launcher and its server processes, while it runs | `local/.data/instance.json`. Each server's process also records itself before it becomes the server, outside the data directory: in `$XDG_STATE_HOME/kfp-local/instances/` (by default `~/.local/state/kfp-local/instances/`), in a file named after the installation's registration there, with `.apiserver` or `.ui` added. `instance.json` says which directory that is (`records`), so the next start finds the files also from a shell with another `XDG_STATE_HOME` |
| Containers of running tasks | `docker ps --filter name=kfp-` |

`make -C local gc` releases what finished runs still hold. `make -C local
clean` removes the virtual environment, the payload and built wheels and keeps
the data.

`make -C local clean-data` deletes the runs, artifacts and logs. The launcher
does it (`delete_data` in `src/kfp_local/instance.py`), holding what a
start holds: the lock on the data directory that `kfp local` takes, and the
worker lock that an API server holds while it executes runs, whoever started
it. It also holds, alone, the lock that every process shares while it has the
database open (`metadata.sqlite.use.lock`), which it only gets when none has.
All are held until everything is deleted, so nothing can start over data that
is being deleted.

That covers the processes of Kubeflow Pipelines: the launcher, the API server
and a worker take these locks. Another program with the database open takes
none of them, and the target cannot see it. Close a `sqlite3` session, a
database browser or anything else of yours that has `metadata.sqlite` open
before you run the target: it would delete the database under them.

It refuses, and deletes nothing:

| While | What to do |
| --- | --- |
| No `kfp local` has set the directory up: it has no `kfp-local.installation` file, the launcher's mark, and is taken for something else, a mistyped `DATA_DIR` say. A file named `lock` is not enough | Check `DATA_DIR`. A data directory from before installations were marked is refused by the launcher too, with the one-line command that marks it |
| The installation runs, or is starting or stopping | Stop it |
| A `kfp local` that was killed has left `instance.json`, and maybe servers | Start it again, which stops them, and stop it |
| An API server that `kfp local` did not start executes runs over the database | Stop that server; the message names its process |
| A server has the database open without executing runs: an API server started with `RUNTIME_WORKER=external`, say | Stop that server; the message names the lock it holds |
| A task that was running when the server stopped has not been released: the database is what says which containers are that task's | Start it again, let its runs end or terminate them, `make -C local gc`, stop it |
| `metadata.sqlite` is a link whose links do not come to an end, or a part of where it leads cannot be looked at: which database it is cannot be told, and so not which locks are its own. The API server does not start over such a path either | Repair the link |
| The database has task attempts in flight (rows in its table `runtime_tasks`), wherever they are staged: a server that somebody started by hand over this database can stage them outside the data directory | For attempts of the installation's own server: start it again, let its runs end or terminate them, `make -C local gc`, stop it. For attempts of a server or worker that was started by hand with its own staging root (`Runtime.StagingRoot`): start that one again the same way, with the same staging root, and let it release them. The files of those attempts are under that root, and a server started by `kfp local` looks for them under the data directory instead |
| The database cannot be read to see that: it is damaged, or another program has it locked | Close the other program; delete a damaged database yourself |
| `metadata.sqlite` is a link to a database inside `artifacts/`, `logs/` or `runtime/`: the database's lock would be deleted with the directory, and a deleted lock keeps no server out | Move the database out of that directory, or delete the data yourself |

Only what an installation keeps is deleted: `metadata.sqlite` and the files
SQLite keeps beside it, `artifacts/`, `logs/` and `runtime/`. Anything else in
the directory stays, so a project that was used as a data directory keeps its
own files. A launcher only sets up a directory that holds none of those names
yet, and leaves its mark there, `kfp-local.installation`; the mark stays. The
three lock files, `lock`, `metadata.sqlite.worker.lock` and
`metadata.sqlite.use.lock`, stay as well: a lock that is deleted keeps nobody
out. The next start begins from nothing all the same. When `metadata.sqlite`
is a link, the two locks beside its target are held as well as those in the
data directory, and the link is deleted, not the database it leads to. The
target uses the virtual environment's Python and, when `make -C local clean`
has removed that, `python3` from `PATH`, which must be 3.11 or newer.

### Test

```shell
make -C local test           # the launcher and the SDK's "kfp local" command; seconds, needs no Docker
make -C local test-backend   # the runtime and the API server; needs Docker and python3
make -C local test-e2e       # pipelines on a real server, on both executors; ten to twenty minutes
make -C local smoke          # the wheel, installed: "kfp local ui" for real, one pipeline; a few minutes, needs no Docker
```

The launcher's tests start stand-in servers in place of the API server and
the UI, so they need neither a payload nor Docker. One test alone:

```shell
local/.venv/bin/python -m pytest local/tests/cli_test.py -k closing_the_terminal
```

The end-to-end suite is `backend/test/kfp_runtime`. It builds the API server
itself, starts it on SQLite with no kubeconfig, and drives it over REST. One
scenario alone:

```shell
KFP_RUNTIME_E2E=1 go test ./backend/test/kfp_runtime -count=1 -run TestTasksShareAWorkspace
```

Without `KFP_RUNTIME_E2E` the suite is skipped. `KFP_REQUIRE_DOCKER=1` and
`KFP_REQUIRE_PYTHON=1` turn a missing Docker daemon or Python into a failure
instead of a skip, which is what CI sets.

Before pushing, run the repository's hooks on what you changed:

```shell
uv run --frozen --extra dev pre-commit run --from-ref upstream/main --to-ref HEAD
```

### When it does not work

| Symptom | Cause and fix |
| --- | --- |
| `Building the UI needs Node.js ...` | `node` on `PATH` is not the version in `frontend/.nvmrc`. Install that version, or install mise |
| The UI shows the old code, or a blank page, after `make client` | The UI server was not restarted. Stop `make -C local ui`, start it again and reload the tab |
| `the Docker daemon is not reachable` | Start Docker, or use `EXECUTOR=subprocess` |
| `A local installation is already running over ...` | Another `kfp local` uses `local/.data`. Stop it, or pass another `DATA_DIR` |
| `Pipelines are already being executed over ...` | An API server that `kfp local` did not start, or has no record of starting, uses the same database, for example one you ran from the IDE. The message names its process; stop it. The server holds `metadata.sqlite.worker.lock` while it runs |
| A run stays pending after you pulled new commits | The data directory is from an older build: runs are registered with the runtime when they are created, and runs created before that was introduced are not picked up. Submit the run again, or `make -C local clean-data` |
| A backend change has no effect | `make -C local apiserver` was not run, or the server was not restarted |

### Without the Makefile

Build only the payload and point an editable install at it:

```shell
python local/build.py --payload-only /tmp/kfp-local-payload
pip install -e local -e sdk/python
KFP_LOCAL_PAYLOAD_DIR=/tmp/kfp-local-payload kfp local ui
```

## Build the wheel

The wheel contains a compiled API server and the built UI, so it is specific
to an operating system and CPU architecture. Building needs the same tools as
above.

```shell
make -C local wheel              # or: python local/build.py
pip install local/dist/kfp_local-*.whl ./sdk/python
```

A macOS wheel runs on macOS 13 and newer; set `MACOSX_DEPLOYMENT_TARGET` to
build for another version. A Linux wheel needs the glibc of the machine that
built it, or a newer one.
