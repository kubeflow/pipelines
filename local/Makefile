# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Development tasks for kfp-local. Everything they create stays in this
# directory and is ignored by git:
#
#   .venv/     a virtual environment with kfp-local and the SDK, both editable
#   .payload/  the compiled API server and the built UI
#   .data/     the installation's database, artifacts and logs
#
# Start with:  make -C local ui

ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/..)
LOCAL := $(ROOT)/local

VENV ?= $(LOCAL)/.venv
PAYLOAD ?= $(LOCAL)/.payload
DATA_DIR ?= $(LOCAL)/.data
PYTHON_VERSION ?= 3.12
# docker, or subprocess to run lightweight Python components without Docker.
EXECUTOR ?= docker
# Extra arguments for "kfp local ui" and "kfp local server", such as
# ARGS="--no-browser --ui-port 8080".
ARGS ?=
# The pipeline that "make run" submits, and its arguments as JSON.
PIPELINE ?= $(ROOT)/test_data/sdk_compiled_pipelines/valid/critical/pythonic_artifacts_test_pipeline.yaml
ARGUMENTS ?= {}

KFP := KFP_LOCAL_PAYLOAD_DIR=$(PAYLOAD) $(VENV)/bin/kfp
PYTHON := $(VENV)/bin/python

# Building the UI needs exactly the Node.js version the frontend pins. When
# another one is on PATH, the pinned one is taken from mise if it is there.
NODE_VERSION := $(patsubst v%,%,$(shell cat $(ROOT)/frontend/.nvmrc))
NODE_RUN := $(shell \
	if [ "$$(node --version 2>/dev/null)" = "v$(NODE_VERSION)" ]; then echo ""; \
	elif command -v mise >/dev/null 2>&1; then echo "mise exec node@$(NODE_VERSION) --"; \
	else echo "missing-node"; fi)
# Installing the frontend's packages again is slow; skip it when they are there.
NPM_INSTALL := $(if $(wildcard $(ROOT)/frontend/node_modules),--skip-npm-install,)

.DEFAULT_GOAL := help

.PHONY: help
help: ## List these tasks
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@echo
	@echo "  Variables: EXECUTOR=$(EXECUTOR)  DATA_DIR=$(DATA_DIR)  ARGS='$(ARGS)'"

# ---- Running ----------------------------------------------------------------

.PHONY: ui
ui: $(VENV)/.installed $(PAYLOAD)/manifest.json ## Start the API server and the UI; builds what is missing first
	$(KFP) local ui --data-dir $(DATA_DIR) --executor $(EXECUTOR) $(ARGS)

.PHONY: server
server: $(VENV)/.installed $(PAYLOAD)/manifest.json ## Start the API server without the UI
	$(KFP) local server --data-dir $(DATA_DIR) --executor $(EXECUTOR) $(ARGS)

.PHONY: env
env: ## Print exports for the SDK; use as: eval "$(make -s -C local env)"
	@$(KFP) local env --data-dir $(DATA_DIR)

.PHONY: run
run: ## Submit PIPELINE to the running installation and wait for it
	@$(KFP) local env --data-dir $(DATA_DIR) > /dev/null
	@eval "$$($(KFP) local env --data-dir $(DATA_DIR))" && \
	PIPELINE='$(PIPELINE)' ARGUMENTS='$(ARGUMENTS)' $(PYTHON) -W ignore -c 'import json, os, sys; \
	from kfp import client; \
	c = client.Client(); \
	run = c.create_run_from_pipeline_package(os.environ["PIPELINE"], arguments=json.loads(os.environ["ARGUMENTS"])); \
	done = c.wait_for_run_completion(run.run_id, timeout=3600); \
	print("Run", run.run_id, done.state); \
	sys.exit(0 if done.state == "SUCCEEDED" else 1)'

.PHONY: gc
gc: ## Release what finished runs still hold
	$(KFP) local gc --data-dir $(DATA_DIR)

# ---- Building ---------------------------------------------------------------

.PHONY: venv
venv: $(VENV)/.installed ## Create the virtual environment

# Both packages are installed editable, so only a change of their dependencies
# needs this again.
$(VENV)/.installed: $(LOCAL)/pyproject.toml $(ROOT)/sdk/python/pyproject.toml
	uv venv --allow-existing --python $(PYTHON_VERSION) $(VENV)
	uv pip install --python $(PYTHON) -e $(LOCAL) -e $(ROOT)/sdk/python pytest
	@touch $@

.PHONY: payload
payload: check-node ## Rebuild the API server and the UI from the working tree
	rm -rf $(PAYLOAD)
	$(NODE_RUN) python3 $(LOCAL)/build.py --payload-only $(PAYLOAD) $(NPM_INSTALL)

# Built when missing. After changing the backend or the frontend, run
# "make apiserver", "make client" or "make payload".
$(PAYLOAD)/manifest.json:
	$(MAKE) payload

.PHONY: apiserver
apiserver: $(PAYLOAD)/manifest.json ## Rebuild only the API server into the payload (seconds, after a backend change)
	cd $(ROOT) && CGO_ENABLED=1 go build -o $(PAYLOAD)/bin/apiserver ./backend/src/apiserver

.PHONY: client
client: check-node $(PAYLOAD)/manifest.json ## Rebuild only the browser application into the payload (after a frontend change)
	cd $(ROOT)/frontend && $(NODE_RUN) npm run build:tailwind && $(NODE_RUN) npm exec -- vite build
	rm -rf $(PAYLOAD)/ui/client
	cp -R $(ROOT)/frontend/build $(PAYLOAD)/ui/client
	@echo "Restart the server and reload the browser tab to see the new build."

.PHONY: wheel
wheel: check-node ## Build the distributable wheel into local/dist
	$(NODE_RUN) python3 $(LOCAL)/build.py $(NPM_INSTALL)

.PHONY: check-node
check-node:
	@if [ "$(NODE_RUN)" = "missing-node" ]; then \
		echo "Building the UI needs Node.js $(NODE_VERSION) (frontend/.nvmrc), and 'node' on PATH is $$(node --version 2>/dev/null || echo absent)."; \
		echo "Install it, or install mise, which this Makefile uses to fetch that version."; \
		exit 1; \
	fi

# ---- Testing ----------------------------------------------------------------

.PHONY: test
test: $(VENV)/.installed ## Test the launcher and the SDK's "kfp local" command; needs no Docker
	$(PYTHON) -m pytest $(LOCAL)
	cd $(ROOT) && uv run --frozen --extra dev pytest sdk/python/kfp/cli/local_test.py -q

.PHONY: test-backend
test-backend: ## Test the runtime and the API server; needs Docker and python3
	cd $(ROOT) && KFP_REQUIRE_DOCKER=1 KFP_REQUIRE_PYTHON=1 go test ./backend/src/v2/runtime/... ./backend/src/apiserver/...

.PHONY: test-e2e
test-e2e: ## Run pipelines on a real server, end to end, on both executors (about ten minutes)
	cd $(ROOT) && KFP_RUNTIME_E2E=1 go test ./backend/test/kfp_runtime -count=1 -timeout 60m

.PHONY: smoke
smoke: check-node ## Build the wheel, install it, start "kfp local ui", run a pipeline and stop (a few minutes; needs no Docker)
	cd $(ROOT) && $(NODE_RUN) python3 $(LOCAL)/smoke.py $(NPM_INSTALL)

# ---- Cleaning ---------------------------------------------------------------

.PHONY: clean
clean: ## Remove the virtual environment, the payload and built wheels; keeps the data
	rm -rf $(VENV) $(PAYLOAD) $(LOCAL)/dist

# The launcher deletes the data, since it is the launcher that knows when that
# is safe: delete_data in src/kfp_local/instance.py holds what a launcher
# and an API server hold while they run, and refuses while tasks that were
# running when the server stopped have not been released. Looking first and
# deleting afterwards, as a shell command does, leaves room for either to
# start in between.
#
# It needs the launcher's sources and no package, so after "make clean" has
# removed the virtual environment, python3 from PATH runs it.
.PHONY: clean-data
clean-data: ## Delete the installation's runs, artifacts and logs
	@python="$(PYTHON)"; [ -x "$$python" ] || python=python3; \
	PYTHONPATH="$(LOCAL)/src" "$$python" -c 'import sys; from kfp_local import runtime; sys.exit(runtime.delete_data(sys.argv[1]))' "$(DATA_DIR)"
