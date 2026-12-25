# Copyright 2022 The Kubeflow Authors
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

# Pre-built images for faster development (default: enabled for speed)
# Set USE_PREBUILT_IMAGE=false when:
# - Dockerfile dependencies have been updated
# - CI validation fails due to tool version mismatches
# - Working on API generation toolchain changes
USE_PREBUILT_IMAGE ?= true
# Validate USE_PREBUILT_IMAGE value
ifneq ($(USE_PREBUILT_IMAGE),true)
ifneq ($(USE_PREBUILT_IMAGE),false)
$(error USE_PREBUILT_IMAGE must be 'true' or 'false', got '$(USE_PREBUILT_IMAGE)')
endif
endif
PREBUILT_REMOTE_IMAGE=ghcr.io/kubeflow/kfp-api-generator:master
IMAGE_TAG=kfp-api-generator

.PHONY: all
all: golang python

ifeq ($(USE_PREBUILT_IMAGE),true)
.PHONY: ensure-prebuilt-generator-image
ensure-prebuilt-generator-image:
	docker image inspect "$(PREBUILT_REMOTE_IMAGE)" >/dev/null 2>&1 || \
		bash ../.github/resources/scripts/docker-pull-with-retry.sh "$(PREBUILT_REMOTE_IMAGE)"

golang python: ensure-prebuilt-generator-image
endif

.PHONY: clean
clean: clean-go clean-python

# Generate proto packages using either pre-built image (fast) or source build (accurate).
# Use USE_PREBUILT_IMAGE=false to build from source for guaranteed accuracy.
.PHONY: golang
golang: v2alpha1/*.proto
ifeq ($(USE_PREBUILT_IMAGE),true)
	docker run --pull=never --interactive --rm \
		--user $$(id -u):$$(id -g) --env GOOGLEAPIS_COMMIT="$(GOOGLEAPIS_COMMIT)" \
		--mount type=bind,source="$$(pwd)/..",target=/go/src/github.com/kubeflow/pipelines \
		$(PREBUILT_REMOTE_IMAGE)  \
		sh -c 'cd /go/src/github.com/kubeflow/pipelines/api && make generate'
else
	$(MAKE) golang-from-source
endif

# Generate proto packages by building api-generator image from source.
.PHONY: golang-from-source
golang-from-source: ensure-api-generator-image v2alpha1/*.proto
	docker run --interactive --rm \
		--user $$(id -u):$$(id -g) --env GOOGLEAPIS_COMMIT="$(GOOGLEAPIS_COMMIT)" \
		--mount type=bind,source="$$(pwd)/..",target=/go/src/github.com/kubeflow/pipelines \
		$(IMAGE_TAG)  \
		sh -c 'cd /go/src/github.com/kubeflow/pipelines/api && make generate'

# Delete all generated proto go packages.
.PHONY: clean-go
clean-go:
	rm -rf v2alpha1/go
	rm -f v2alpha1/google/rpc/status.proto

# Generate SDK-owned Python bindings using the existing generator image.
# Use USE_PREBUILT_IMAGE=false to build from source for guaranteed accuracy.
.PHONY: python
python: fetch-protos
ifeq ($(USE_PREBUILT_IMAGE),true)
	docker run --pull=never --interactive --rm \
		--user $$(id -u):$$(id -g) \
		-v "$$(pwd)/..":"/go/src/github.com/kubeflow/pipelines":z \
		$(PREBUILT_REMOTE_IMAGE) \
		python3 /go/src/github.com/kubeflow/pipelines/api/v2alpha1/python/generate_proto.py
else
	$(MAKE) python-from-source
endif

# Build Python package by building api-generator image from source.
.PHONY: python-from-source
python-from-source: ensure-api-generator-image fetch-protos
	docker run --interactive --rm \
		--user $$(id -u):$$(id -g) \
		-v "$$(pwd)/..":"/go/src/github.com/kubeflow/pipelines":z \
		$(IMAGE_TAG) \
		python3 /go/src/github.com/kubeflow/pipelines/api/v2alpha1/python/generate_proto.py

# Build and locally install Python package using editable mode for development.
.PHONY: python-dev
python-dev: v2alpha1/pipeline_spec.proto fetch-protos
	python3 v2alpha1/python/generate_proto.py

# Delete all generated Python packages
.PHONY: clean-python
clean-python:
	rm -rf v2alpha1/python/build
	rm -rf v2alpha1/python/dist
	rm -rf v2alpha1/python/kfp_pipeline_spec.egg-info
	rm -rf v2alpha1/google
	rm -f ../sdk/python/kfp/pipeline_spec/pipeline_spec_pb2.py
	rm -f v2alpha1/google/rpc/status.proto

###########################################
# The following are IMPLEMENTATION DETAILS.
###########################################

# Generates proto packages locally, this should only be called:
# * during development
# * inside the prebuilt docker container
.PHONY: generate
generate: go_pipelinespec go_cachekey

go_pipelinespec: v2alpha1/pipeline_spec.proto fetch-protos
	mkdir -p v2alpha1/go/pipelinespec
	cd v2alpha1 && protoc -I=. \
		--go_out=go/pipelinespec \
		--go_opt=paths=source_relative \
		pipeline_spec.proto

go_cachekey: v2alpha1/pipeline_spec.proto v2alpha1/cache_key.proto
	mkdir -p v2alpha1/go/cachekey
	cd v2alpha1 && protoc -I=. \
		--go_out=go/cachekey \
		--go_opt=paths=source_relative \
		cache_key.proto

#########################################
# The following are dependencies
# Required for compiling the proto files
#########################################

# The generator image exports a different revision for its own build.
# Pass our selection through to the nested make in both Go generation paths.
VENDORED_GOOGLEAPIS_COMMIT := 047d3a8ac7f75383855df0166144f891d7af08d9
GOOGLEAPIS_COMMIT ?= $(VENDORED_GOOGLEAPIS_COMMIT)
PROTOBUF_TAG ?= v26.0
PROTO_DST_DIR := v2alpha1/google
TMP_PROTOBUF_DIR := /tmp/protobuf-src

.PHONY: fetch-protos fetch-googleapis fetch-protobuf protoc-gen-go clean-protobuf-tmp

fetch-protos: fetch-googleapis fetch-protobuf

fetch-googleapis:
	@mkdir -p $(PROTO_DST_DIR)/rpc
ifeq ($(GOOGLEAPIS_COMMIT),$(VENDORED_GOOGLEAPIS_COMMIT))
	cp ../backend/api/v2/google/rpc/status.proto $(PROTO_DST_DIR)/rpc/status.proto
else
	@echo "Downloading google/rpc/status.proto from googleapis@$(GOOGLEAPIS_COMMIT)..."
	@# Authenticate with GITHUB_TOKEN when set to avoid anonymous per-IP 429
	@# rate limits on raw.githubusercontent.com. The bearer header is passed
	@# through a temporary WGETRC file, never on the command line, so it
	@# cannot leak into an echoed recipe or CI log. The whole recipe is
	@# @-suppressed for the same reason. If the authenticated fetch fails
	@# (e.g. token scoping), it falls back to an anonymous fetch, so behavior
	@# is never worse than without a token; both paths keep the retries.
	@wget_cmd="wget --tries=3 --waitretry=10 --retry-on-http-error=429,500,502,503 -qO $(PROTO_DST_DIR)/rpc/status.proto https://raw.githubusercontent.com/googleapis/googleapis/$(GOOGLEAPIS_COMMIT)/google/rpc/status.proto"; \
	if [ -n "$$GITHUB_TOKEN" ]; then \
		wgetrc=$$(mktemp "$${TMPDIR:-/tmp}/kfp-proto-wgetrc.XXXXXX"); \
		printf 'header = Authorization: Bearer %s\n' "$$GITHUB_TOKEN" > "$$wgetrc"; \
		WGETRC=$$wgetrc $$wget_cmd || $$wget_cmd; \
		status=$$?; \
		rm -f "$$wgetrc"; \
	else \
		$$wget_cmd; \
		status=$$?; \
	fi; \
	exit $$status
endif

fetch-protobuf: clean-protobuf-tmp
	@for attempt in 1 2 3; do \
		rm -rf $(TMP_PROTOBUF_DIR); \
		git clone --depth 1 --branch $(PROTOBUF_TAG) https://github.com/protocolbuffers/protobuf.git $(TMP_PROTOBUF_DIR) && break; \
		echo "git clone of protobuf failed (attempt $$attempt); retrying in 10s..."; \
		sleep 10; \
	done
	@test -d $(TMP_PROTOBUF_DIR)/src/google/protobuf
	@mkdir -p $(PROTO_DST_DIR)/protobuf
	@cp $(TMP_PROTOBUF_DIR)/src/google/protobuf/*.proto $(PROTO_DST_DIR)/protobuf/

clean-protobuf-tmp:
	@rm -rf $(TMP_PROTOBUF_DIR)

protoc-gen-go:
	go install google.golang.org/protobuf/cmd/protoc-gen-go

# Build the API generator image via the canonical target in backend/api
.PHONY: ensure-api-generator-image
ensure-api-generator-image:
	$(MAKE) -C ../backend/api image
