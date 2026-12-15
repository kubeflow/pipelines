# Copyright 2021-2022 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# 1. Build api server application
FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS builder
WORKDIR /go/src/github.com/kubeflow/pipelines

COPY ./go.mod ./
COPY ./go.sum ./
COPY ./kubernetes_platform/go.mod ./kubernetes_platform/go.mod
COPY ./api/go.mod ./api/go.mod

# Fall back to fetching modules directly from source on any module proxy
# error (the default comma separator only falls back on 404/410), so a
# transient proxy.golang.org failure cannot fail the build.
ENV GOPROXY=https://proxy.golang.org|direct
RUN GO111MODULE=on go mod download
RUN go list -mod=readonly -m -f '{{.Version}}' github.com/argoproj/argo-workflows/v4 > /tmp/argo-version

COPY . .
RUN GO111MODULE=on go build -buildvcs=true -mod=readonly -o /bin/apiserver ./backend/src/apiserver
RUN GO111MODULE=on go build -buildvcs=true -mod=readonly -o /bin/mlmd-migrate ./backend/src/apiserver/migration/mlmd/cmd/mlmd-migrate
RUN GO111MODULE=on go build -buildvcs=true -mod=readonly -o /bin/credential-rotation ./backend/src/agent/credentialrotation/cmd

# 2. Compile preloaded pipeline samples
FROM python:3.15-slim-trixie@sha256:b70a7fb3e60ceaf202ec9643be7d05cfddd334840ec58c54cda64242d743e41d AS compiler
RUN apt-get update -y && apt-get install --no-install-recommends -y -q default-jdk python3-setuptools python3-dev jq wget curl protobuf-compiler make git
RUN pip install uv

WORKDIR /workspace
COPY pyproject.toml uv.lock ./
COPY sdk/python ./sdk/python
COPY kubernetes_platform/python ./kubernetes_platform/python
COPY kubernetes_platform/proto ./kubernetes_platform/proto
COPY api/Makefile ./api/Makefile
COPY api/v2alpha1/python ./api/v2alpha1/python
COPY api/v2alpha1/pipeline_spec.proto ./api/v2alpha1/pipeline_spec.proto
# Ensure clean checkouts include generated pipeline spec Python module.
RUN make -C api fetch-protos && \
    python3 /workspace/api/v2alpha1/python/generate_proto.py && \
    python3 /workspace/kubernetes_platform/python/generate_proto.py
RUN uv sync --frozen --no-dev
ENV PATH="/workspace/.venv/bin:$PATH"

ARG TARGETARCH
RUN echo "Building for architecture: ${TARGETARCH}"

# Download the Argo CLI matching the runtime module so that the samples are
# validated with the same release KFP builds against.
COPY --from=builder /tmp/argo-version /tmp/argo-version
RUN ARGO_VERSION="$(cat /tmp/argo-version)" && \
    curl -fsSL -H "Accept: application/octet-stream" \
        https://github.com/argoproj/argo-workflows/releases/download/${ARGO_VERSION}/argo-linux-$TARGETARCH.gz \
    -o argo-linux-$TARGETARCH.gz && \
    gunzip argo-linux-$TARGETARCH.gz && \
    chmod +x argo-linux-$TARGETARCH && \
    mv ./argo-linux-$TARGETARCH /usr/local/bin/argo

WORKDIR /
COPY ./samples /samples
COPY backend/src/apiserver/config/sample_config.json /samples/

# Compiling the preloaded samples.
# The default image is replaced with the GCR-hosted python image.
RUN apt-get update && apt-get install -y jq
RUN set -ex; \
    echo "Checking sample_config.json"; \
    cat /samples/sample_config.json; \
    jq ".pipelines[].file" --raw-output /samples/sample_config.json | while read pipeline_yaml; do \
    pipeline_py="${pipeline_yaml%.yaml}"; \
    echo "Compiling: $pipeline_py"; \
    python3 "$pipeline_py" || exit 1; \
    echo "Checking output..."; \
    ls "$pipeline_py.yaml" || exit 1; \
    done

# 3. Start api web server
FROM debian:stable-slim@sha256:a64d9dbf633e2a2503afac76be521dc25d9b5765150b30d31a3914d4ae969cab

ARG COMMIT_SHA=unknown
ENV COMMIT_SHA=${COMMIT_SHA}
ARG TAG_NAME=unknown
ENV TAG_NAME=${TAG_NAME}
ENV LOG_LEVEL=info

WORKDIR /bin

# Adding CA certificate so API server can download pipeline through URL and wget is used for liveness/readiness probe command
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates wget zlib1g libc6 libc-bin \
    && dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libc6)" ge '2.41-12+deb13u5' \
    && dpkg --compare-versions "$(dpkg-query -W -f='${Version}' libc-bin)" ge '2.41-12+deb13u5' \
    && dpkg --compare-versions "$(dpkg-query -W -f='${Version}' zlib1g)" ge '1:1.3.dfsg+really1.3.1-1+deb13u1' \
    && rm -rf /var/lib/apt/lists/*

COPY backend/src/apiserver/config/ /config
COPY --from=builder /bin/apiserver /bin/apiserver
COPY --from=builder /bin/mlmd-migrate /bin/mlmd-migrate
COPY --from=builder /bin/credential-rotation /bin/credential-rotation

COPY --from=compiler /samples/ /samples/
RUN chmod +x /bin/apiserver && /bin/mlmd-migrate --help

# Pin sample doc links to the commit that built the backend image
RUN sed -E "s#/(blob|tree)/(master|main)/#/\1/${COMMIT_SHA}/#g" -i /config/sample_config.json && \
    sed -E "s#%252F(master|main)%252F#%252F${COMMIT_SHA}%252F#g" -i /config/sample_config.json

# Expose apiserver port
EXPOSE 8888

# Start the apiserver
CMD ["/bin/sh", "-c", "/bin/apiserver --config=/config --sampleconfig=/config/sample_config.json -logtostderr=true --logLevel=${LOG_LEVEL}"]
