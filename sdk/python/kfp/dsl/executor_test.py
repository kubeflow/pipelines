# Copyright 2021 The Kubeflow Authors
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
"""Tests for kfp.dsl.executor."""

import contextlib
import json
import os
import shutil
import sys
import tempfile
import unittest
from typing import Callable, Dict, List, Literal, NamedTuple, Optional, Union
from unittest import mock

from absl.testing import parameterized

from kfp import dsl
from kfp.dsl import Input, Output, executor
from kfp.dsl.task_final_status import PipelineTaskFinalStatus
from kfp.dsl.types import artifact_types
from kfp.dsl.types.artifact_types import Artifact, Dataset, Metrics, Model
from kfp.dsl.types.type_annotations import InputPath, OutputPath


class ExecutorTest(parameterized.TestCase):
    @classmethod
    def setUp(cls):
        cls.maxDiff = None
        cls._test_dir = tempfile.mkdtemp()

        cls.prev_gcs_prefix = artifact_types._GCS_LOCAL_MOUNT_PREFIX
        cls.prev_minio_prefix = artifact_types._MINIO_LOCAL_MOUNT_PREFIX
        cls.prev_s3_prefix = artifact_types._S3_LOCAL_MOUNT_PREFIX

        artifact_types._GCS_LOCAL_MOUNT_PREFIX = cls._test_dir + '/'
        artifact_types._MINIO_LOCAL_MOUNT_PREFIX = cls._test_dir + '/minio/'
        artifact_types._S3_LOCAL_MOUNT_PREFIX = cls._test_dir + '/s3/'

    @classmethod
    def tearDown(cls):
        artifact_types._GCS_LOCAL_MOUNT_PREFIX = cls.prev_gcs_prefix
        artifact_types._MINIO_LOCAL_MOUNT_PREFIX = cls.prev_minio_prefix
        artifact_types._S3_LOCAL_MOUNT_PREFIX = cls.prev_s3_prefix

    def execute(self, func: Callable, executor_input: str) -> None:
        executor_input_dict = json.loads(
            executor_input % {'test_dir': self._test_dir}
        )

        executor.Executor(
            executor_input=executor_input_dict, function_to_execute=func
        ).execute()
        return executor_input_dict['outputs']['outputFile']

    def execute_and_load_output_metadata(
        self, func: Callable, executor_input: str
    ) -> dict:
        output_file = self.execute(func, executor_input)
        with open(output_file) as f:
            return json.loads(f.read())

    def test_input_and_output_parameters(self):
        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "input_parameter": "Hello, KFP"
            }
          },
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(input_parameter: str) -> str:
            self.assertEqual(input_parameter, 'Hello, KFP')
            return input_parameter

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        self.assertEqual(
            {'parameterValues': {'Output': 'Hello, KFP'}}, output_metadata
        )

    def test_write_output_parameter_value_rejects_unsupported_type(
        self,
    ) -> None:
        executor_input = {
            'inputs': {},
            'outputs': {
                'parameters': {
                    'Output': {'outputFile': 'gs://some-bucket/output'}
                },
                'outputFile': os.path.join(
                    self._test_dir, 'output_metadata.json'
                ),
            },
        }

        def test_func() -> str:
            return 'unused'

        test_executor = executor.Executor(
            executor_input=executor_input, function_to_execute=test_func
        )

        with self.assertRaisesRegex(
            ValueError,
            r"Unable to serialize output parameter 'Output' of type "
            r"<class 'set'>: \{1\}",
        ):
            test_executor.write_output_parameter_value('Output', {1})

    @parameterized.parameters(
        ([{1}], list),
        ({'nested': {1}}, dict),
    )
    def test_nested_unsupported_value_leaves_metadata_file_unchanged(
        self, return_value: Union[list, dict], return_type: type
    ) -> None:
        self._assert_metadata_unchanged(
            return_value, return_type, TypeError, 'set is not JSON serializable'
        )

    def test_oversized_integer_leaves_metadata_file_unchanged(self) -> None:
        limit = getattr(sys, 'get_int_max_str_digits', lambda: 0)()
        if not limit:
            self.skipTest('Integer string conversion limit is disabled')
        self._assert_metadata_unchanged(
            10**limit, int, ValueError, 'Exceeds the limit'
        )

    def _assert_metadata_unchanged(
        self,
        return_value: Union[list, dict, int],
        return_type: type,
        error: type,
        message: str,
    ) -> None:
        metadata_path = os.path.join(self._test_dir, 'output_metadata.json')
        with open(metadata_path, 'w') as f:
            f.write('{"existing": true}')

        def test_func() -> return_type:
            return return_value

        test_executor = executor.Executor(
            executor_input={
                'inputs': {},
                'outputs': {'outputFile': metadata_path},
            },
            function_to_execute=test_func,
        )

        with self.assertRaisesRegex(error, message):
            test_executor.write_executor_output(test_func())

        with open(metadata_path) as f:
            self.assertEqual(f.read(), '{"existing": true}')

    def test_builtin_generic_list_parameter(self):
        if sys.version_info < (3, 9):
            self.skipTest('Built-in generics require Python >= 3.9')

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "num_list": [1, 2, 3]
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(num_list: list[int]) -> None:
            self.assertEqual(num_list, [1, 2, 3])

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_builtin_generic_dict_parameter(self):
        if sys.version_info < (3, 9):
            self.skipTest('Built-in generics require Python >= 3.9')

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "mapping": {"a": 1, "b": 2}
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(mapping: dict[str, int]) -> None:
            self.assertEqual(mapping, {'a': 1, 'b': 2})

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_input_artifact_custom_type(self):
        executor_input = """\
        {
          "inputs": {
            "artifacts": {
              "input_artifact_one": {
                "artifacts": [
                  {
                    "metadata": {},
                    "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                    "type": {
                      "schemaTitle": "google.VertexDataset"
                    },
                    "uri": "gs://some-bucket/input_artifact_one"
                  }
                ]
              }
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        class VertexDataset(dsl.Artifact):
            schema_title = 'google.VertexDataset'
            schema_version = '0.0.0'

            @property
            def path(self) -> str:
                return self.uri.replace(
                    'gs://', artifact_types._GCS_LOCAL_MOUNT_PREFIX
                )

        def test_func(input_artifact_one: Input[VertexDataset]):
            self.assertEqual(
                input_artifact_one.uri, 'gs://some-bucket/input_artifact_one'
            )
            self.assertEqual(
                input_artifact_one.path,
                os.path.join(
                    artifact_types._GCS_LOCAL_MOUNT_PREFIX,
                    'some-bucket/input_artifact_one',
                ),
            )
            self.assertEqual(
                input_artifact_one.name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
            )
            self.assertIsInstance(input_artifact_one, VertexDataset)

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_input_artifact(self):
        executor_input = """\
        {
          "inputs": {
            "artifacts": {
              "input_artifact_one": {
                "artifacts": [
                  {
                    "metadata": {},
                    "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                    "type": {
                      "schemaTitle": "google.VertexDataset"
                    },
                    "uri": "gs://some-bucket/input_artifact_one"
                  }
                ]
              }
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(input_artifact_one: Input[Dataset]):
            self.assertEqual(
                input_artifact_one.uri, 'gs://some-bucket/input_artifact_one'
            )
            self.assertEqual(
                input_artifact_one.path,
                os.path.join(self._test_dir, 'some-bucket/input_artifact_one'),
            )
            self.assertEqual(
                input_artifact_one.name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
            )
            self.assertIsInstance(input_artifact_one, Dataset)

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_output_parameter(self):
        executor_input = """\
        {
          "outputs": {
            "parameters": {
              "output_parameter_path": {
                "outputFile": "%(test_dir)s/gcs/some-bucket/some_task/nested/output_parameter"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(output_parameter_path: OutputPath(str)):
            # Test that output parameters just use the passed in filename.
            self.assertEqual(
                output_parameter_path,
                self._test_dir
                + '/gcs/some-bucket/some_task/nested/output_parameter',
            )
            with open(output_parameter_path, 'w') as f:
                f.write('Hello, World!')

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_input_path_artifact(self):
        executor_input = """\
      {
        "inputs": {
          "artifacts": {
            "input_artifact_one_path": {
              "artifacts": [
                {
                  "metadata": {},
                  "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                  "type": {
                    "schemaTitle": "system.Dataset"
                  },
                  "uri": "gs://some-bucket/input_artifact_one"
                }
              ]
            }
          }
        },
        "outputs": {
          "outputFile": "%(test_dir)s/output_metadata.json"
        }
      }
      """

        def test_func(input_artifact_one_path: InputPath('Dataset')):
            self.assertEqual(
                input_artifact_one_path,
                os.path.join(self._test_dir, 'some-bucket/input_artifact_one'),
            )

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_output_path_artifact(self):
        executor_input = """\
      {
        "outputs": {
          "artifacts": {
            "output_artifact_one_path": {
              "artifacts": [
                {
                  "metadata": {},
                  "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                  "type": {
                    "schemaTitle": "system.Model"
                  },
                  "uri": "gs://some-bucket/output_artifact_one"
                }
              ]
            }
          },
          "outputFile": "%(test_dir)s/output_metadata.json"
        }
      }
      """

        def test_func(output_artifact_one_path: OutputPath('Model')):
            self.assertEqual(
                output_artifact_one_path,
                os.path.join(self._test_dir, 'some-bucket/output_artifact_one'),
            )

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_output_metadata(self):
        executor_input = """\
      {
        "outputs": {
          "artifacts": {
            "output_artifact_two": {
              "artifacts": [
                {
                  "metadata": {},
                  "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                  "type": {
                    "schemaTitle": "system.Metrics"
                  },
                  "uri": "gs://some-bucket/output_artifact_two"
                }
              ]
            }
          },
          "outputFile": "%(test_dir)s/output_metadata.json"
        }
      }
      """

        def test_func(output_artifact_two: Output[Metrics]):
            output_artifact_two.metadata['key_1'] = 'value_1'
            output_artifact_two.metadata['key_2'] = 2
            output_artifact_two.uri = 'new-uri'

            # log_metric works here since the schema is specified as Metrics.
            output_artifact_two.log_metric('metric', 0.9)

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'output_artifact_two': {
                        'artifacts': [
                            {
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'new-uri',
                                'metadata': {
                                    'key_1': 'value_1',
                                    'key_2': 2,
                                    'metric': 0.9,
                                },
                            }
                        ]
                    }
                }
            },
        )

    def test_function_string_output(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first_message": "Hello",
          "second_message": ", ",
          "third_message": "World"
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(
            first_message: str,
            second_message: str,
            third_message: str,
        ) -> str:
            return first_message + second_message + third_message

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {'Output': 'Hello, World'},
            },
        )

    def test_function_with_int_output(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first": 40,
          "second": 2
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: int, second: int) -> int:
            return first + second

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {'Output': 42},
            },
        )

    @parameterized.parameters(
        {
            'executor_input': """{
                "inputs": { "parameterValues": { "first": 0.0, "second":
                1.2 } }, "outputs": { "parameters": { "Output": { "outputFile":
                "gs://some-bucket/output" } }, "outputFile":
                "%(test_dir)s/output_metadata.json" } }""",
            'expected_output_metadata': {
                'parameterValues': {'Output': 1.2},
            },
        },
        {
            'executor_input': """\
            {
              "inputs": {
                "parameterValues": {
                  "first": 1,
                  "second": 2
                }
              },
              "outputs": {
                "parameters": {
                  "Output": {
                    "outputFile": "gs://some-bucket/output"
                  }
                },
                "outputFile": "%(test_dir)s/output_metadata.json"
              }
            }
            """,
            'expected_output_metadata': {
                'parameterValues': {'Output': 3},
            },
        },
    )
    def test_function_with_float_output(
        self, executor_input, expected_output_metadata
    ):

        def test_func(first: float, second: float) -> float:
            return first + second

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, expected_output_metadata)

    @parameterized.named_parameters(
        ('float', float),
        ('optional_float', Optional[float]),
        ('float_literal', Literal[1.0, 2.0]),
        ('optional_float_literal', Optional[Literal[1.0, 2.0]]),
    )
    def test_whole_number_float_input_is_passed_as_float(self, annotation):
        # The backend writes the executor input with Go's protojson, which
        # encodes a whole-number double such as 2.0 as 2, so json.loads
        # returns an int for a float-typed input.
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "factor": 2,
          "count": 3,
          "flag": true
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """
        received = {}

        def test_func(factor: annotation, count: int, flag: bool) -> str:
            received.update(factor=factor, count=count, flag=flag)
            return ''

        self.execute(test_func, executor_input)

        self.assertIs(type(received['factor']), float)
        self.assertEqual(received['factor'], 2.0)
        self.assertIs(type(received['count']), int)
        self.assertIs(received['flag'], True)

    def test_function_with_list_output(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first": 40,
          "second": 2
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: int, second: int) -> List:
            return [first, second]

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {'Output': [40, 2]},
            },
        )

    def test_function_with_dict_output(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first": 40,
          "second": 2
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: int, second: int) -> Dict:
            return {'first': first, 'second': second}

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {'Output': {'first': 40, 'second': 2}},
            },
        )

    def test_function_with_typed_list_output(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first": 40,
          "second": 2
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: int, second: int) -> List[int]:
            return [first, second]

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {'Output': [40, 2]},
            },
        )

    def test_function_with_typed_dict_output(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first": 40,
          "second": 2
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: int, second: int) -> Dict[str, int]:
            return {'first': first, 'second': second}

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {'Output': {'first': 40, 'second': 2}},
            },
        )

    def test_artifact_output1(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first":  "Hello",
          "second": "World"
        }
      },
      "outputs": {
        "artifacts": {
          "output": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          }
        },
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: str, second: str, output: Output[Artifact]) -> str:
            with open(output.path, 'w') as f:
                f.write('artifact output')
            return first + ', ' + second

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'output': {
                        'artifacts': [
                            {
                                'metadata': {},
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'gs://some-bucket/output',
                            }
                        ]
                    }
                },
                'parameterValues': {'Output': 'Hello, World'},
            },
        )

        with open(os.path.join(self._test_dir, 'some-bucket/output'), 'r') as f:
            artifact_payload = f.read()
        self.assertEqual(artifact_payload, 'artifact output')

    def test_artifact_output2(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "first":  "Hello",
          "second": "World"
        }
      },
      "outputs": {
        "artifacts": {
          "Output": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(first: str, second: str) -> Artifact:
            return first + ', ' + second

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'Output': {
                        'artifacts': [
                            {
                                'metadata': {},
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'gs://some-bucket/output',
                            }
                        ]
                    }
                },
            },
        )

        with open(os.path.join(self._test_dir, 'some-bucket/output'), 'r') as f:
            artifact_payload = f.read()
        self.assertEqual(artifact_payload, 'Hello, World')

    def test_output_artifact3(self):
        executor_input = """\
        {
          "outputs": {
            "artifacts": {
              "output_artifact_one": {
                "artifacts": [
                  {
                    "metadata": {},
                    "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                    "type": {
                      "schemaTitle": "system.Model"
                    },
                    "uri": "gs://some-bucket/output_artifact_one"
                  }
                ]
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(output_artifact_one: Output[Model]):
            self.assertEqual(
                output_artifact_one.uri, 'gs://some-bucket/output_artifact_one'
            )

            self.assertEqual(
                output_artifact_one.path,
                os.path.join(self._test_dir, 'some-bucket/output_artifact_one'),
            )
            self.assertEqual(
                output_artifact_one.name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
            )
            self.assertIsInstance(output_artifact_one, Model)

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_output_artifact_with_custom_path(self):
        executor_input = """\
        {
          "outputs": {
            "artifacts": {
              "output_artifact_one": {
                "artifacts": [
                  {
                    "metadata": {},
                    "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                    "type": {
                      "schemaTitle": "system.Dataset"
                    },
                    "uri": "gs://some-bucket/output_artifact_one"
                  }
                ]
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """
        custom_path = os.path.join(self._test_dir, 'custom', 'output_artifact')

        def test_func(output_artifact_one: Output[Dataset]):
            output_artifact_one.custom_path = custom_path

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'output_artifact_one': {
                        'artifacts': [
                            {
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'gs://some-bucket/output_artifact_one',
                                'metadata': {},
                                'custom_path': custom_path,
                            }
                        ]
                    }
                }
            },
        )

    def test_literal_return_annotations(self):
        executor_input = """\
    {
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          },
          "level": {
            "outputFile": "gs://some-bucket/level"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def returns_literal() -> Literal['a', 'b']:
            return 'a'

        def returns_optional_literal() -> Optional[Literal['a', 'b']]:
            return 'b'

        def returns_named_tuple() -> NamedTuple(
            'Outputs', [('level', Literal[1, 2])]
        ):
            return (2,)

        for test_func, expected in (
            (returns_literal, {'Output': 'a'}),
            (returns_optional_literal, {'Output': 'b'}),
            (returns_named_tuple, {'level': 2}),
        ):
            with self.subTest(test_func=test_func.__name__):
                output_metadata = self.execute_and_load_output_metadata(
                    test_func, executor_input
                )
                self.assertDictEqual(
                    output_metadata, {'parameterValues': expected}
                )

    def test_named_tuple_output(self):
        executor_input = """\
        {
          "outputs": {
            "artifacts": {
              "output_dataset": {
                "artifacts": [
                  {
                    "metadata": {},
                    "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                    "type": {
                      "schemaTitle": "system.Dataset"
                    },
                    "uri": "gs://some-bucket/output_dataset"
                  }
                ]
              }
            },
            "parameters": {
              "output_int": {
                "outputFile": "gs://some-bucket/output_int"
              },
              "output_string": {
                "outputFile": "gs://some-bucket/output_string"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        # Functions returning named tuples should work.
        def func_returning_named_tuple() -> NamedTuple(
            'Outputs',
            [
                ('output_dataset', Dataset),
                ('output_int', int),
                ('output_string', str),
            ],
        ):
            from collections import namedtuple

            output = namedtuple(
                'Outputs', ['output_dataset', 'output_int', 'output_string']
            )
            return output('Dataset contents', 101, 'Some output string')

        # Functions returning plain tuples should work too.
        def func_returning_plain_tuple() -> NamedTuple(
            'Outputs',
            [
                ('output_dataset', Dataset),
                ('output_int', int),
                ('output_string', str),
            ],
        ):
            return ('Dataset contents', 101, 'Some output string')

        for test_func in [
            func_returning_named_tuple,
            func_returning_plain_tuple,
        ]:
            output_metadata = self.execute_and_load_output_metadata(
                test_func, executor_input
            )

            self.assertDictEqual(
                output_metadata,
                {
                    'artifacts': {
                        'output_dataset': {
                            'artifacts': [
                                {
                                    'metadata': {},
                                    'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                    'uri': 'gs://some-bucket/output_dataset',
                                }
                            ]
                        }
                    },
                    'parameterValues': {
                        'output_int': 101,
                        'output_string': 'Some output string',
                    },
                },
            )

            with open(
                os.path.join(self._test_dir, 'some-bucket/output_dataset'), 'r'
            ) as f:
                artifact_payload = f.read()
            self.assertEqual(artifact_payload, 'Dataset contents')

    def test_function_with_optional_inputs(self):
        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "first_message": "Hello",
              "second_message": "World"
            }
          },
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(
            first_message: str = 'default value',
            second_message: Optional[str] = None,
            third_message: Optional[str] = None,
            fourth_argument: str = 'abc',
            fifth_argument: int = 100,
            sixth_argument: float = 1.23,
            seventh_argument: bool = True,
            eighth_argument: list = [1, 2],
            ninth_argument: dict = {'a': 1},
        ) -> str:
            return (
                f'{first_message} ({type(first_message)}), '
                f'{second_message} ({type(second_message)}), '
                f'{third_message} ({type(third_message)}), '
                f'{fourth_argument} ({type(fourth_argument)}), '
                f'{fifth_argument} ({type(fifth_argument)}), '
                f'{sixth_argument} ({type(sixth_argument)}), '
                f'{seventh_argument} ({type(seventh_argument)}), '
                f'{eighth_argument} ({type(eighth_argument)}), '
                f'{ninth_argument} ({type(ninth_argument)}).'
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {
                    'Output': "Hello (<class 'str'>), "
                    "World (<class 'str'>), "
                    "None (<class 'NoneType'>), "
                    "abc (<class 'str'>), "
                    "100 (<class 'int'>), "
                    "1.23 (<class 'float'>), "
                    "True (<class 'bool'>), "
                    "[1, 2] (<class 'list'>), "
                    "{'a': 1} (<class 'dict'>)."
                },
            },
        )

    def test_function_with_optional_input_artifact(self):
        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(a: Optional[Input[Artifact]] = None):
            self.assertIsNone(a)

        self.execute(test_func, executor_input)

    def test_function_with_pipeline_task_final_status(self):
        executor_input = """\
    {
      "inputs": {
        "parameterValues": {
          "status": {"error":{"code":9,"message":"The DAG failed because some tasks failed. The failed tasks are: [fail-op]."},"pipelineJobResourceName":"projects/123/locations/us-central1/pipelineJobs/pipeline-456", "pipelineTaskName": "upstream-task", "state":"FAILED"}
        }
      },
      "outputs": {
        "parameters": {
          "Output": {
            "outputFile": "gs://some-bucket/output"
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(status: PipelineTaskFinalStatus) -> str:
            return (
                f'Pipeline status: {status.state}\n'
                f'Job resource name: {status.pipeline_job_resource_name}\n'
                f'Pipeline task name: {status.pipeline_task_name}\n'
                f'Error code: {status.error_code}\n'
                f'Error message: {status.error_message}'
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(
            output_metadata,
            {
                'parameterValues': {
                    'Output': 'Pipeline status: FAILED\n'
                    'Job resource name: projects/123/locations/us-central1/pipelineJobs/pipeline-456\n'
                    'Pipeline task name: upstream-task\n'
                    'Error code: 9\n'
                    'Error message: The DAG failed because some tasks failed. The failed tasks are: [fail-op].'
                },
            },
        )

    def test_component_with_input_path(self):
        executor_input = """\
        {
            "inputs": {
                "artifacts": {
                    "dataset_one_path": {
                        "artifacts": [
                            {
                                "name": "84085",
                                "type": {
                                    "instanceSchema": ""
                                },
                                "uri": "gs://mlpipeline/v2/artifacts/my-test-pipeline-beta/b2b0cdee-b15c-48ff-b8bc-a394ae46c854/preprocess/output_dataset_one",
                                "metadata": {
                                    "display_name": "output_dataset_one"
                                }
                            }
                        ]
                    }
                },
                "parameterValues": {
                    "input_bool": true,
                    "input_dict": {
                        "A": 1,
                        "B": 2
                    },
                    "input_list": [
                        "a",
                        "b",
                        "c"
                    ],
                    "message": "here is my message",
                    "num_steps": 100
                }
            },
            "outputs": {
                "artifacts": {
                    "model": {
                        "artifacts": [
                            {
                                "type": {
                                    "schemaTitle": "system.Model",
                                    "schemaVersion": "0.0.1"
                                },
                                "uri": "gs://mlpipeline/v2/artifacts/my-test-pipeline-beta/b2b0cdee-b15c-48ff-b8bc-a394ae46c854/train/model"
                            }
                        ]
                    }
                },
            "outputFile": "%(test_dir)s/output_metadata.json"
            }
        }
        """
        path = os.path.join(
            self._test_dir,
            'mlpipeline/v2/artifacts/my-test-pipeline-beta/b2b0cdee-b15c-48ff-b8bc-a394ae46c854/preprocess/output_dataset_one',
        )
        os.makedirs(os.path.dirname(path))
        with open(path, 'w+') as f:
            f.write('data!')

        def test_func(
            # Use InputPath to get a locally accessible path for the input artifact
            # of type `Dataset`.
            dataset_one_path: InputPath('Dataset'),
            # An input parameter of type string.
            message: str,
            # Use Output[T] to get a metadata-rich handle to the output artifact
            # of type `Dataset`.
            model: Output[Model],
            # An input parameter of type bool.
            input_bool: bool,
            # An input parameter of type dict.
            input_dict: Dict[str, int],
            # An input parameter of type List[str].
            input_list: List[str],
            # An input parameter of type int with a default value.
            num_steps: int = 100,
        ):
            """Dummy Training step."""
            with open(dataset_one_path) as input_file:
                dataset_one_contents = input_file.read()

            line = (
                f'dataset_one_contents: {dataset_one_contents} || '
                f'message: {message} || '
                f'input_bool: {input_bool}, type {type(input_bool)} || '
                f'input_dict: {input_dict}, type {type(input_dict)} || '
                f'input_list: {input_list}, type {type(input_list)} \n'
            )

            with open(model.path, 'w') as output_file:
                for i in range(num_steps):
                    output_file.write(f'Step {i}\n{line}\n=====\n')

            # model is an instance of Model artifact, which has a .metadata dictionary
            # to store arbitrary metadata for the output artifact.
            model.metadata['accuracy'] = 0.9

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        self.assertEqual(
            output_metadata,
            {
                'artifacts': {
                    'model': {
                        'artifacts': [
                            {
                                'name': '',
                                'uri': 'gs://mlpipeline/v2/artifacts/my-test-pipeline-beta/b2b0cdee-b15c-48ff-b8bc-a394ae46c854/train/model',
                                'metadata': {'accuracy': 0.9},
                            }
                        ]
                    }
                }
            },
        )

    @mock.patch.dict(
        os.environ,
        {'CLUSTER_SPEC': json.dumps({'task': {'type': 'workerpool0'}})},
        clear=True,
    )
    def test_distributed_training_strategy_write(self):
        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "input_parameter": "Hello, KFP"
            }
          },
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(input_parameter: str):
            self.assertEqual(input_parameter, 'Hello, KFP')

        self.execute(
            func=test_func,
            executor_input=executor_input,
        )
        self.assertTrue(
            os.path.exists(os.path.join(self._test_dir, 'output_metadata.json'))
        )

    @mock.patch.dict(
        os.environ,
        {'CLUSTER_SPEC': json.dumps({'task': {'type': 'workerpool1'}})},
        clear=True,
    )
    def test_distributed_training_strategy_no_write(self):
        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "input_parameter": "Hello, KFP"
            }
          },
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(input_parameter: str):
            self.assertEqual(input_parameter, 'Hello, KFP')

        self.execute(
            func=test_func,
            executor_input=executor_input,
        )
        self.assertFalse(
            os.path.exists(os.path.join(self._test_dir, 'output_metadata.json'))
        )

    def test_single_artifact_input(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_artifact": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_artifact",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_artifact"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_artifact: Input[Artifact]):
            self.assertIsInstance(input_artifact, Artifact)
            self.assertEqual(
                input_artifact.name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_artifact',
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_list_of_artifact_input(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_datasets": {
            "artifacts": [
              {
                "metadata": {"rows": 10},
                "name": "datasets/0",
                "type": {
                  "schemaTitle": "system.Dataset"
                },
                "uri": "gs://some-bucket/output/input_dataset_0"
              },
              {
                "metadata": {"rows": 20},
                "name": "datasets/1",
                "type": {
                  "schemaTitle": "system.Dataset"
                },
                "uri": "gs://some-bucket/output/input_dataset_1"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_datasets: Input[List[Dataset]]):
            self.assertIsInstance(input_datasets, list)
            self.assertLen(input_datasets, 2)
            for index, artifact in enumerate(input_datasets):
                self.assertIsInstance(artifact, Dataset)
                self.assertEqual(artifact.name, f'datasets/{index}')
                self.assertEqual(
                    artifact.uri,
                    f'gs://some-bucket/output/input_dataset_{index}',
                )
                self.assertEqual(artifact.metadata['rows'], (index + 1) * 10)

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_single_artifact_input_pythonic(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_artifact": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_artifact",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_artifact"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_artifact: Artifact):
            self.assertIsInstance(input_artifact, Artifact)
            self.assertEqual(
                input_artifact.name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_artifact',
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_single_artifact_input_pythonic_with_optional(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_artifact": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_artifact",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_artifact"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_artifact: Optional[Artifact] = None):
            self.assertIsInstance(input_artifact, Artifact)
            self.assertEqual(
                input_artifact.name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_artifact',
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_single_artifact_output_pythonic(self):
        executor_input = """\
    {
      "inputs": {},
      "outputs": {
        "artifacts": {
          "Output": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func() -> Artifact:
            return Artifact(
                uri='gs://manually_specified_bucket/foo',
                metadata={'data': 123},
            )

        with temporary_envvar('VERTEX_AI_PIPELINES_RUN_LABELS', '12325'):
            output_metadata = self.execute_and_load_output_metadata(
                test_func, executor_input
            )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'Output': {
                        'artifacts': [
                            {
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'gs://manually_specified_bucket/foo',
                                'metadata': {'data': 123},
                            }
                        ]
                    }
                },
            },
        )

    def test_single_artifact_output_pythonic_with_get_uri(self):
        executor_input = """\
    {
      "inputs": {},
      "outputs": {
        "artifacts": {
          "Output": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          }
        },
        "outputFile": "%(test_dir)s/another_bucket/output_metadata.json"
      }
    }
    """

        def test_func() -> Artifact:
            return Artifact(
                uri=dsl.get_uri(suffix='my_artifact'),
                metadata={'data': 123},
            )

        with temporary_envvar('VERTEX_AI_PIPELINES_RUN_LABELS', '12325'):
            output_metadata = self.execute_and_load_output_metadata(
                test_func, executor_input
            )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'Output': {
                        'artifacts': [
                            {
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'gs://another_bucket/my_artifact',
                                'metadata': {'data': 123},
                            }
                        ]
                    }
                },
            },
        )

    def test_multiple_artifact_output_pythonic_with_get_uri(self):
        executor_input = """\
    {
      "inputs": {},
      "outputs": {
        "artifacts": {
          "a": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          },
          "d": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/321",
                "type": {
                  "schemaTitle": "system.Dataset"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          }
        },
        "outputFile": "%(test_dir)s/another_bucket/output_metadata.json"
      }
    }
    """

        def test_func() -> NamedTuple('outputs', a=Artifact, d=Dataset):
            outputs = NamedTuple('outputs', a=Artifact, d=Dataset)
            return outputs(
                a=Artifact(
                    uri=dsl.get_uri(suffix='artifact'),
                    metadata={'data': 123},
                ),
                d=Dataset(
                    uri=dsl.get_uri(suffix='dataset'),
                    metadata={},
                ),
            )

        with temporary_envvar('VERTEX_AI_PIPELINES_RUN_LABELS', '12325'):
            output_metadata = self.execute_and_load_output_metadata(
                test_func, executor_input
            )

        self.assertDictEqual(
            output_metadata,
            {
                'artifacts': {
                    'a': {
                        'artifacts': [
                            {
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/123',
                                'uri': 'gs://another_bucket/artifact',
                                'metadata': {'data': 123},
                            }
                        ]
                    },
                    'd': {
                        'artifacts': [
                            {
                                'name': 'projects/123/locations/us-central1/metadataStores/default/artifacts/321',
                                'uri': 'gs://another_bucket/dataset',
                                'metadata': {},
                            }
                        ]
                    },
                },
            },
        )

    def test_warns_if_artifact_name_for_vertex(self):
        executor_input = """\
    {
      "inputs": {},
      "outputs": {
        "artifacts": {
          "Output": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/123",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output"
              }
            ]
          }
        },
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func() -> Artifact:
            return Artifact(
                name='illegal_custom_name',
                uri='gs://manually_specified_bucket/foo',
                metadata={'data': 123},
            )

        with temporary_envvar('VERTEX_AI_PIPELINES_RUN_LABELS', '12325'):
            with self.assertWarnsRegex(
                RuntimeWarning,
                r'If you are running your pipeline Vertex AI Pipelines, you should not provide a name for your artifact\. It will be set to the Vertex artifact resource name projects/123/locations/us-central1/metadataStores/default/artifacts/123 by default\. Got value for name: illegal_custom_name\.',
            ):
                self.execute_and_load_output_metadata(test_func, executor_input)

    def test_list_of_artifacts_input(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_list": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/0",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_list/0"
              },
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/1",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_list/1"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_list: Input[List[Artifact]]):
            self.assertEqual(len(input_list), 2)
            self.assertEqual(
                input_list[0].name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/0',
            )
            self.assertEqual(
                input_list[1].name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/1',
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_empty_list_of_artifacts_input(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_list": {}
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_list: Input[List[Artifact]]) -> None:
            self.assertEqual(input_list, [])

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_list_of_artifacts_input_pythonic(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_list": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/0",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_list/0"
              },
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/1",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_list/1"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_list: List[Artifact]):
            self.assertEqual(len(input_list), 2)
            self.assertEqual(
                input_list[0].name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/0',
            )
            self.assertEqual(
                input_list[1].name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/1',
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})

    def test_list_of_artifacts_input_pythonic_with_optional(self):
        executor_input = """\
    {
      "inputs": {
        "artifacts": {
          "input_list": {
            "artifacts": [
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/0",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_list/0"
              },
              {
                "metadata": {},
                "name": "projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/1",
                "type": {
                  "schemaTitle": "system.Artifact"
                },
                "uri": "gs://some-bucket/output/input_list/1"
              }
            ]
          }
        }
      },
      "outputs": {
        "outputFile": "%(test_dir)s/output_metadata.json"
      }
    }
    """

        def test_func(input_list: List[Artifact] = None):
            self.assertEqual(len(input_list), 2)
            self.assertEqual(
                input_list[0].name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/0',
            )
            self.assertEqual(
                input_list[1].name,
                'projects/123/locations/us-central1/metadataStores/default/artifacts/input_list/1',
            )

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )

        self.assertDictEqual(output_metadata, {})


class TestDictToArtifact(parameterized.TestCase):
    @parameterized.parameters(
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.Artifact'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': artifact_types.Artifact,
            'expected_type': artifact_types.Artifact,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.Model'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': artifact_types.Model,
            'expected_type': artifact_types.Model,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.Dataset'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': artifact_types.Dataset,
            'expected_type': artifact_types.Dataset,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.Metrics'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': artifact_types.Metrics,
            'expected_type': artifact_types.Metrics,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.ClassificationMetrics'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': artifact_types.ClassificationMetrics,
            'expected_type': artifact_types.ClassificationMetrics,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.SlicedClassificationMetrics'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': artifact_types.SlicedClassificationMetrics,
            'expected_type': artifact_types.SlicedClassificationMetrics,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.HTML'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': None,
            'expected_type': artifact_types.HTML,
        },
        {
            'runtime_artifact': {
                'metadata': {},
                'name': 'input_artifact_one',
                'type': {'schemaTitle': 'system.Markdown'},
                'uri': 'gs://some-bucket/input_artifact_one',
            },
            'artifact_cls': None,
            'expected_type': artifact_types.Markdown,
        },
    )
    def test_dict_to_artifact_kfp_artifact(
        self,
        runtime_artifact,
        artifact_cls,
        expected_type,
    ):
        # with artifact_cls
        self.assertIsInstance(
            executor.create_artifact_instance(
                runtime_artifact, fallback_artifact_cls=artifact_cls
            ),
            expected_type,
        )

        # without artifact_cls
        self.assertIsInstance(
            executor.create_artifact_instance(runtime_artifact), expected_type
        )


@contextlib.contextmanager
def temporary_envvar(key: str, value: str) -> None:
    # Save the old value if it exists
    old_value = os.environ.get(key, None)

    # Set the new value
    os.environ[key] = value

    try:
        yield
    finally:
        # Restore the old value or delete the key if it didn't exist before
        if old_value is not None:
            os.environ[key] = old_value
        else:
            del os.environ[key]


try:
    import pydantic
except ImportError:
    pydantic = None


@unittest.skipIf(pydantic is None, 'pydantic is not installed')
class TestPydanticBaseModelExecutorSupport(parameterized.TestCase):
    @classmethod
    def setUp(cls):
        cls._test_dir = tempfile.mkdtemp()

    def execute_and_load_output_metadata(
        self, func: Callable, executor_input: str
    ) -> dict:
        executor_input_dict = json.loads(
            executor_input % {'test_dir': self._test_dir}
        )
        executor.Executor(
            executor_input=executor_input_dict, function_to_execute=func
        ).execute()
        with open(executor_input_dict['outputs']['outputFile']) as f:
            return json.loads(f.read())

    def test_pydantic_basemodel_input_is_validated(self):

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "my_data": {"foo": "bar"}
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(my_data: MyModel) -> None:
            self.assertIsInstance(my_data, MyModel)
            self.assertEqual(my_data.foo, 'bar')

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_optional_pydantic_basemodel_input_is_validated(self):

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "my_data": {"foo": "bar"}
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(my_data: Optional[MyModel] = None) -> None:
            self.assertIsInstance(my_data, MyModel)
            self.assertEqual(my_data.foo, 'bar')

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_pydantic_basemodel_output_is_serialized(self):

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func() -> MyModel:
            return MyModel(foo='bar')

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        self.assertEqual(
            {'parameterValues': {'Output': {'foo': 'bar'}}}, output_metadata
        )

    def test_pydantic_basemodel_output_is_serialized_by_alias(self):

        class MyModel(pydantic.BaseModel):
            name: str = pydantic.Field(alias='personName')

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func() -> MyModel:
            return MyModel(personName='Alice')

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        wire_value = output_metadata['parameterValues']['Output']
        self.assertEqual({'personName': 'Alice'}, wire_value)
        # the serialized wire value must round trip back through
        # model_validate() using the same model.
        self.assertEqual(
            MyModel(personName='Alice'), MyModel.model_validate(wire_value)
        )

    def test_pydantic_basemodel_input_is_validated_by_alias(self):

        class MyModel(pydantic.BaseModel):
            name: str = pydantic.Field(alias='personName')

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "my_data": {"personName": "Alice"}
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(my_data: MyModel) -> None:
            self.assertIsInstance(my_data, MyModel)
            self.assertEqual(my_data.name, 'Alice')

        self.execute_and_load_output_metadata(test_func, executor_input)

    def test_pydantic_basemodel_output_raises_for_unsupported_version(self):

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func() -> MyModel:
            return MyModel(foo='bar')

        original_version = pydantic.VERSION
        pydantic.VERSION = '1.10.13'
        try:
            with self.assertRaisesRegex(TypeError, 'requires pydantic>=2'):
                self.execute_and_load_output_metadata(test_func, executor_input)
        finally:
            pydantic.VERSION = original_version

    def test_pydantic_basemodel_input_raises_for_unsupported_version(self):

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "my_data": {"foo": "bar"}
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func(my_data: MyModel) -> None:
            pass

        original_version = pydantic.VERSION
        pydantic.VERSION = '1.10.13'
        try:
            with self.assertRaisesRegex(TypeError, 'requires pydantic>=2'):
                self.execute_and_load_output_metadata(test_func, executor_input)
        finally:
            pydantic.VERSION = original_version

    def test_optional_pydantic_basemodel_output_is_serialized_when_present(
        self,
    ):

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func() -> Optional[MyModel]:
            return MyModel(foo='bar')

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        self.assertEqual(
            {'parameterValues': {'Output': {'foo': 'bar'}}}, output_metadata
        )

    def test_optional_pydantic_basemodel_output_allows_none(self):
        # A bare (non-NamedTuple) None return short-circuits before
        # handle_single_return_value is ever called (write_executor_output
        # only calls it `if func_output is not None`), so the Optional-None
        # path this test targets is only reachable through a NamedTuple
        # field, where each field is handled independently regardless of
        # whether it's None.

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "output_model": {
                "outputFile": "gs://some-bucket/output_model"
              },
              "output_int": {
                "outputFile": "gs://some-bucket/output_int"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func() -> NamedTuple(
            'Outputs',
            [
                ('output_model', Optional[MyModel]),
                ('output_int', int),
            ],
        ):
            from collections import namedtuple

            output = namedtuple('Outputs', ['output_model', 'output_int'])
            return output(None, 5)

        output_metadata = self.execute_and_load_output_metadata(
            test_func, executor_input
        )
        # The Optional field that was None produces no entry at all, matching
        # how a fully-None (non-NamedTuple) return already omits the key
        # entirely rather than writing a null.
        self.assertEqual(
            {'parameterValues': {'output_int': 5}}, output_metadata
        )

    def test_non_optional_pydantic_basemodel_output_still_rejects_none(self):
        # Regression guard: only an Optional-typed field may legitimately be
        # None. A non-Optional MyModel field returning None must still
        # raise, same as before Optional[BaseModel] support was added.

        class MyModel(pydantic.BaseModel):
            foo: str

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "output_model": {
                "outputFile": "gs://some-bucket/output_model"
              },
              "output_int": {
                "outputFile": "gs://some-bucket/output_int"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def test_func() -> NamedTuple(
            'Outputs',
            [
                ('output_model', MyModel),
                ('output_int', int),
            ],
        ):
            from collections import namedtuple

            output = namedtuple('Outputs', ['output_model', 'output_int'])
            return output(None, 5)

        with self.assertRaisesRegex(ValueError, 'returned value of type'):
            self.execute_and_load_output_metadata(test_func, executor_input)

    def test_rootmodel_scalar_output_and_input_round_trip(self):

        class IntRoot(pydantic.RootModel[int]):
            pass

        output_executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "parameters": {
              "Output": {
                "outputFile": "gs://some-bucket/output"
              }
            },
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def produce() -> IntRoot:
            return IntRoot(5)

        output_metadata = self.execute_and_load_output_metadata(
            produce, output_executor_input
        )
        # A RootModel dumps to its root value directly, not a dict.
        self.assertEqual({'parameterValues': {'Output': 5}}, output_metadata)

        input_executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "my_data": 5
            }
          },
          "outputs": {
            "outputFile": "%(test_dir)s/output_metadata.json"
          }
        }
        """

        def consume(my_data: IntRoot) -> None:
            self.assertIsInstance(my_data, IntRoot)
            self.assertEqual(my_data.root, 5)

        self.execute_and_load_output_metadata(consume, input_executor_input)


class TestTaskConfigDeserialization(parameterized.TestCase):
    @classmethod
    def setUpClass(cls):
        super().setUpClass()
        cls.maxDiff = None
        cls._test_dir = tempfile.mkdtemp()

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls._test_dir)
        super().tearDownClass()

    def test_resource_claims_deserialized_from_json(self):
        from kfp.dsl.task_config import TaskConfig

        value = {
            'tolerations': [{'key': 'k', 'operator': 'Exists'}],
            'resourceClaims': [
                {'name': 'gpu', 'resourceClaimTemplateName': 'gpu-template'},
            ],
        }
        config = TaskConfig(
            affinity=value.get('affinity'),
            tolerations=value.get('tolerations'),
            node_selector=value.get('nodeSelector'),
            env=value.get('env'),
            volumes=value.get('volumes'),
            volume_mounts=value.get('volumeMounts'),
            resources=value.get('resources'),
            resource_claims=value.get('resourceClaims'),
        )
        self.assertIsNotNone(config.resource_claims)
        self.assertEqual(len(config.resource_claims), 1)
        self.assertEqual(config.resource_claims[0]['name'], 'gpu')
        self.assertEqual(
            config.resource_claims[0]['resourceClaimTemplateName'],
            'gpu-template',
        )
        self.assertIsNotNone(config.tolerations)

    def test_executor_deserializes_resource_claims_via_task_config(self):
        from kfp.dsl.task_config import TaskConfig

        received = {}

        def my_component(task_config: TaskConfig):
            received['claims'] = task_config.resource_claims

        executor_input = {
            'inputs': {
                'parameterValues': {
                    'task_config': {
                        'resourceClaims': [
                            {
                                'name': 'gpu',
                                'resourceClaimTemplateName': 'gpu-template',
                            }
                        ],
                    },
                },
            },
            'outputs': {
                'outputFile': os.path.join(
                    self._test_dir, 'output_metadata.json'
                ),
            },
        }

        executor.Executor(
            executor_input=executor_input,
            function_to_execute=my_component,
        ).execute()

        self.assertIsNotNone(received.get('claims'))
        self.assertEqual(len(received['claims']), 1)
        self.assertEqual(received['claims'][0]['name'], 'gpu')
        self.assertEqual(
            received['claims'][0]['resourceClaimTemplateName'], 'gpu-template'
        )


class TestLiteralParameterExecutor(parameterized.TestCase):
    """Regression tests for P1: Executor.is_parameter() recognizing Literal
    annotations."""

    @parameterized.parameters(
        {'annotation': Literal['a', 'b', 'c']},
        {'annotation': Literal[1, 2, 3]},
        {'annotation': Literal[1.0, 2.0]},
        {'annotation': Optional[Literal['x', 'y']]},
    )
    def test_is_parameter_recognizes_literal_annotations(self, annotation):
        """Literal and Optional[Literal] annotations should be recognized as
        parameters."""
        self.assertTrue(executor.is_parameter(annotation))

    def test_literal_parameter_execution_with_supplied_value(self):
        """A Literal parameter should receive the supplied runtime value, not
        its default."""

        def comp_with_literal(choice: Literal['a', 'b'] = 'a') -> str:
            return choice

        executor_input = """\
        {
          "inputs": {
            "parameterValues": {
              "choice": "b"
            }
          },
          "outputs": {
            "outputFile": "%%(test_dir)s/output"
          }
        }
        """ % {'test_dir': tempfile.gettempdir()}

        with tempfile.TemporaryDirectory() as test_dir:
            executor_input_dict = json.loads(
                executor_input % {'test_dir': test_dir}
            )
            result_path = executor.Executor(
                executor_input=executor_input_dict,
                function_to_execute=comp_with_literal,
            ).execute()

            with open(result_path) as f:
                output = json.loads(f.read())

            # Should receive 'b', not the default 'a'
            self.assertEqual(output['parameterValues']['Output'], 'b')

    def test_literal_parameter_execution_without_supplied_value_uses_default(
        self,
    ):
        """A Literal parameter without a supplied value should use its Python
        default."""

        def comp_with_literal(choice: Literal['a', 'b'] = 'a') -> str:
            return choice

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "outputFile": "%%(test_dir)s/output"
          }
        }
        """ % {'test_dir': tempfile.gettempdir()}

        with tempfile.TemporaryDirectory() as test_dir:
            executor_input_dict = json.loads(
                executor_input % {'test_dir': test_dir}
            )
            result_path = executor.Executor(
                executor_input=executor_input_dict,
                function_to_execute=comp_with_literal,
            ).execute()

            with open(result_path) as f:
                output = json.loads(f.read())

            # Should use the default 'a'
            self.assertEqual(output['parameterValues']['Output'], 'a')

    def test_required_literal_parameter_without_value_raises_error(self):
        """A required Literal parameter missing from inputs should raise
        TypeError."""

        def comp_with_required_literal(choice: Literal['a', 'b']) -> str:
            return choice

        executor_input = """\
        {
          "inputs": {},
          "outputs": {
            "outputFile": "%%(test_dir)s/output"
          }
        }
        """ % {'test_dir': tempfile.gettempdir()}

        with tempfile.TemporaryDirectory() as test_dir:
            executor_input_dict = json.loads(
                executor_input % {'test_dir': test_dir}
            )

            # Should raise TypeError due to missing required parameter
            with self.assertRaises(TypeError):
                executor.Executor(
                    executor_input=executor_input_dict,
                    function_to_execute=comp_with_required_literal,
                ).execute()


if __name__ == '__main__':
    unittest.main()
