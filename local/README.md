# kfp-standalone

The package behind `kfp local`: the Kubeflow Pipelines API server and UI for
one machine, without Kubernetes, and the launcher that starts them. It
implements [KEP-15214](../proposals/15214-kfp-local/README.md).

Users install it through the SDK's `local` extra and never by name:

```shell
pip install "kfp[local]"
kfp local ui
```

**How to use it is documented with the rest of Kubeflow Pipelines, in
[Run pipelines locally](../docs/user-guides/run-locally.md).** This file is
for working on the package.

## How it fits together

| Piece | Where | What it is |
| --- | --- | --- |
| `kfp local` | `sdk/python/kfp/cli/local.py` | The SDK's command. It forwards to this package and says how to install it when it is missing |
| `local` extra | `sdk/python/pyproject.toml` | `kfp-standalone==<SDK version>`; nothing else installs this package |
| Launcher | `local/src/kfp_standalone` | Starts and supervises the API server and the UI server |
| Payload | built into the wheel | The compiled API server and the built UI |

The SDK and this package are released together under one version and pin each
other exactly; `tests/packaging_test.py` fails when the numbers drift apart.
The package is a member of the repository's uv workspace, which is how the
extra resolves in a checkout before anything is published.

## Build from source

The wheel contains a compiled API server and the built UI, so it is specific
to an operating system and CPU architecture. Building needs Go, a C compiler
and Node.js at the versions the repository pins.

```shell
python local/build.py            # writes local/dist/kfp_standalone-*.whl
pip install local/dist/kfp_standalone-*.whl ./sdk/python
```

A macOS wheel runs on macOS 13 and newer; set `MACOSX_DEPLOYMENT_TARGET` to
build for another version. A Linux wheel needs the glibc of the machine that
built it, or a newer one.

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
python local/build.py --payload-only /tmp/kfp-standalone-payload
pip install -e local -e sdk/python
KFP_LOCAL_PAYLOAD_DIR=/tmp/kfp-standalone-payload kfp local ui
```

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
