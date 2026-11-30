#!/bin/bash -e
#
# Copyright 2018-2021 The Kubeflow Authors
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


# The scripts creates a the KF Pipelines API python package.
# Requirements: jq and Java
# To install the prerequisites run the following:
#
# # Debian / Ubuntu:
# sudo apt-get install --no-install-recommends -y -q default-jdk jq
#
# # OS X
# brew tap caskroom/cask
# brew cask install caskroom/versions/java8
# brew install jq

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" > /dev/null && pwd)"
REPO_ROOT="$DIR/../.."
VERSION="$(cat $REPO_ROOT/VERSION)"
if [ -z "$VERSION" ]; then
    echo "ERROR: $REPO_ROOT/VERSION is empty"
    exit 1
fi

codegen_file="${KFP_OPENAPI_GENERATOR_JAR:-/usr/local/share/openapi-generator-cli-4.3.1.jar}"
if [[ ! -s "$codegen_file" ]]; then
    # Direct host runs and previously published tool images use the local cache.
    codegen_file="${TMPDIR:-/tmp}/openapi-generator-cli.jar"
    bash "$DIR/download_openapi_generator.sh" "$codegen_file"
fi

# Java runs after changing directories, but the caller selects the JAR.
if [[ "$codegen_file" != /* ]]; then
    codegen_file="$PWD/$codegen_file"
fi

pushd "$(dirname "$0")"

CURRENT_DIR="$(pwd)"
DIR="$CURRENT_DIR/$API_VERSION/python_http_client"
swagger_file="$CURRENT_DIR/$API_VERSION/swagger/kfp_api_single_file.swagger.json"

if [[ "$API_VERSION" == "v2beta1" ]]; then
    # Annotate the Python generator input without changing the public schema.
    swagger_tmp_dir="$(mktemp -d)"
    trap 'rm -rf "$swagger_tmp_dir"' EXIT
    jq '.definitions.v2beta1PipelineVersionReference["x-kfp-legacy-positional-configuration"] = true' \
        "$swagger_file" > "$swagger_tmp_dir/swagger.json"
    swagger_file="$swagger_tmp_dir/swagger.json"
fi

echo "Removing old content in DIR first."
rm -rf "$DIR"

generator_options=()
if [[ "$API_VERSION" == "v1beta1" ]]; then
    generator_options+=(
        --global-property
        apiTests=false,modelTests=false
    )
fi

echo "Generating python code from swagger json in $DIR."
java -jar "$codegen_file" generate -g python -t "$CURRENT_DIR/$API_VERSION/python_http_client_template" -i "$swagger_file" -o "$DIR" \
    "${generator_options[@]}" -c <(echo '{
    "packageName": "'"kfp_server_api"'",
    "packageVersion": "'"$VERSION"'",
    "packageUrl": "https://github.com/kubeflow/pipelines"
}')

if [[ "$API_VERSION" == "v1beta1" ]]; then
    rm "$DIR/tox.ini" "$DIR/test-requirements.txt"
fi

echo "Removing unnecessary GitLab and TravisCI generated files"
rm $CURRENT_DIR/$API_VERSION/python_http_client/.gitlab-ci.yml
rm $CURRENT_DIR/$API_VERSION/python_http_client/.travis.yml

echo "Copying LICENSE to $DIR"
cp "$CURRENT_DIR/../../LICENSE" "$DIR"

echo "Building the python package in $DIR."
pushd "$DIR"
python3 setup.py --quiet sdist
popd

echo "Run the following commands to update the package on PyPI"
echo "python3 -m pip install twine"
echo "python3 -m twine upload --username kubeflow-pipelines $DIR/dist/*"

echo "Please also push local changes to github.com/kubeflow/pipelines"

popd
