# Copyright 2021 The Kubeflow Authors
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

# Generate client code (go & json) from API protocol buffers
FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS generator
ARG TARGETARCH
ENV PROTOC_VERSION=31.1
ENV GOBIN=/go/bin
# The googleapis repo doesn't use GitHub releases or version tags,
# so we pin a specific commit to make the clone reproducible.
ENV GOOGLEAPIS_COMMIT=68d5196a529174df97c28c70622ffc1c3721815f

# Runtime-coupled Go generators use the exact versions selected by the root
# module. Standalone generator tools use the dedicated tools module so
# Dependabot can update them without adding build-only dependencies to KFP.
COPY go.mod /tmp/kfp-module/go.mod
COPY backend/api/tools/go.mod /tmp/api-generator-tools/go.mod
COPY backend/api/tools/go.sum /tmp/api-generator-tools/go.sum

# Install protoc and Java (needed for KFP server API package generation).
RUN apt-get update -y && apt-get install -y jq sed unzip default-jdk
# The release image inherits this tool. Remote ADD defaults to owner-only access;
# generation runs under the caller's UID.
ADD --checksum=sha256:f438cd16bc1db28d3363e314cefb59384f252361db9cb1a04a322e7eb5b331c1 --chmod=0444 \
    https://repo.maven.apache.org/maven2/org/openapitools/openapi-generator-cli/4.3.1/openapi-generator-cli-4.3.1.jar \
    /usr/local/share/openapi-generator-cli-4.3.1.jar
RUN set -eu; \
    case "${TARGETARCH}" in \
        amd64) protoc_arch=x86_64 ;; \
        arm64) protoc_arch=aarch_64 ;; \
        ppc64le) protoc_arch=ppcle_64 ;; \
        *) echo "Unsupported TARGETARCH: ${TARGETARCH}. Use amd64, arm64, or ppc64le." >&2; exit 1 ;; \
    esac; \
    curl -fL -o protoc.zip "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/protoc-${PROTOC_VERSION}-linux-${protoc_arch}.zip"
RUN unzip -o protoc.zip -d /tmp/protoc && \
    mv /tmp/protoc/bin/protoc /usr/bin/protoc && \
    chmod +x /usr/bin/protoc
RUN unzip -o protoc.zip 'include/*' -d /tmp/protoc && \
    mv /tmp/protoc/include/* /usr/include
RUN rm -f protoc.zip
ENV PROTOCCOMPILER=/usr/bin/protoc
ENV PROTOCINCLUDE=/usr/include/google/protobuf

# Install the Go-based generators at their manifest-selected versions. Keep the
# grpc-gateway options alongside the plugins because protoc imports them.
# Build gateway plugins in a module so the root grpc/text security patches apply;
# go install package@version would silently use upstream's older dependencies.
RUN set -eu; \
    module_version() { cd "$1" && go mod edit -json | jq -er --arg module "$2" '.Require[] | select(.Path == $module) | .Version'; }; \
    grpc_gateway_version="$(module_version /tmp/kfp-module github.com/grpc-ecosystem/grpc-gateway/v2)"; \
    protobuf_go_version="$(module_version /tmp/kfp-module google.golang.org/protobuf)"; \
    protoc_gen_go_grpc_version="$(module_version /tmp/kfp-module google.golang.org/grpc/cmd/protoc-gen-go-grpc)"; \
    grpc_version="$(module_version /tmp/kfp-module google.golang.org/grpc)"; \
    text_version="$(module_version /tmp/kfp-module golang.org/x/text)"; \
    mkdir /tmp/grpc-gateway-build; \
    cd /tmp/grpc-gateway-build; \
    go mod init kfp-grpc-gateway-build; \
    go get "github.com/grpc-ecosystem/grpc-gateway/v2@${grpc_gateway_version}" "google.golang.org/grpc@${grpc_version}" "golang.org/x/text@${text_version}"; \
    go install -mod=mod github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-grpc-gateway github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-openapiv2; \
    go install google.golang.org/protobuf/cmd/protoc-gen-go@"${protobuf_go_version}"; \
    go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@"${protoc_gen_go_grpc_version}"; \
    mkdir -p /protoc-gen-openapiv2; \
    cp -r "/go/pkg/mod/github.com/grpc-ecosystem/grpc-gateway/v2@${grpc_gateway_version}/protoc-gen-openapiv2/options" /protoc-gen-openapiv2/options

# Need to explicitly provide the googleapis protos and the OpenAPI options that were previously present in the grpc-gateway repo.
RUN git init /googleapis && \
    cd /googleapis && \
    git remote add origin https://github.com/googleapis/googleapis.git && \
    git fetch --depth 1 origin ${GOOGLEAPIS_COMMIT} && \
    git checkout FETCH_HEAD
# Build Swagger with the canonical compiler and the locked security patches.
RUN cd /tmp/api-generator-tools && \
    GOBIN=/usr/bin go install -mod=readonly github.com/go-swagger/go-swagger/cmd/swagger

# Use uv for Python builds: pip bundles dependencies independently of upgrades
# to the installed setuptools and HTTP libraries.
COPY --from=ghcr.io/astral-sh/uv:0.13.5@sha256:32a7bb39b496babbd997b0a39a4d66c126bdaf5661b302bf6f06abda8deca6ff /uv /usr/local/bin/uv
RUN apt-get update && apt-get install -y --no-install-recommends python3 && \
    rm -rf /var/lib/apt/lists/*
RUN uv pip install --system --break-system-packages --no-cache setuptools==84.2.1 wheel==0.48.0

# WORKAROUND: https://github.com/docker-library/golang/issues/225#issuecomment-403170792
ENV XDG_CACHE_HOME=/tmp/.cache
# Make all files accessible to non-root users.
RUN chmod -R 777 /usr/bin/
RUN chmod -R 777 /usr/include/google
RUN chmod -R 777 /go
