# KEP-11930: Static Fan-In of Pipeline Task Outputs

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [SDK User Experience](#sdk-user-experience)
  - [Behavior](#behavior)
  - [Backward Compatibility and Migration](#backward-compatibility-and-migration)
- [Design Details](#design-details)
  - [Pipeline Specification](#pipeline-specification)
  - [SDK and Backend](#sdk-and-backend)
  - [KFP Local Considerations](#kfp-local-considerations)
  - [Frontend Considerations](#frontend-considerations)
  - [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Implementation History](#implementation-history)
<!-- /toc -->

## Summary

Kubeflow Pipelines (KFP) can collect outputs from iterations of one task inside
`dsl.ParallelFor`, but it cannot directly bind outputs from independently
instantiated tasks to one ordered `List[...]` input.

This KEP proposes lowering a Python list of scalar pipeline channels, passed to
a compatible list-typed component input, to an ordered list of typed task-input
references:

```python
evaluate_models(
    models=[task_a.output, task_b.output, task_c.output],
)
```

Parameter lists may also contain ordinary constant values. The Python list and
all of its members are known during compilation; this does not make the
submitted pipeline graph dynamic. Every list argument that compiles today
continues to compile.

## Motivation

Ensemble evaluation, model selection, and similar machine-learning workflows
often produce several models using different components and then pass those
models to one evaluator:

```python
@dsl.component
def evaluate_models(models: dsl.Input[List[dsl.Model]]):
    ...


@dsl.pipeline
def pipeline():
    svc = train_svc()
    xgb = train_xgb()
    lr = train_lr()

    evaluate_models(
        models=...,  # No direct way to construct this List[Model].
    )
```

`dsl.Collected(task.output)` supports a different topology: one task output
produced repeatedly inside `dsl.ParallelFor`. It does not represent an ordered
list of independently instantiated task outputs. The current workaround is to
define a fixed number of consumer inputs, coupling the component interface to
one pipeline topology and requiring it to change whenever a producer is added
or removed.

The SDK already accepts parameter channels inside list arguments, but only as
a side effect of placeholder lowering added for nested dictionaries and lists
([#12039](https://github.com/kubeflow/pipelines/pull/12039)). For:

```python
consume(values=[task_a.output, "literal"])
```

the compiler emits a constant list containing
`{{$.inputs.parameters['pipelinechannel--task-a-Output']}}`, plus a hidden
input for each channel. The driver does not resolve placeholders inside
constant lists, so:

- Python components work only because the launcher textually replaces
  placeholders in the serialized executor input. Members lose their types,
  numbers arrive as strings, and a value containing a quote, a backslash, or a
  nested list produces invalid JSON.
- Container components receive the list through another placeholder whose
  nested replacement depends on map iteration order, so they can observe
  unresolved placeholder strings.
- The task inputs recorded by the backend contain placeholders rather than
  resolved values.

Lists containing artifact channels cannot target artifact-list inputs. When
such a list targets a `List` parameter input, the same lowering records each
artifact as if it were an output parameter, which the producer does not have.

Issue [#10840](https://github.com/kubeflow/pipelines/issues/10840) discussed
discovering pipeline channels inside ordinary Python containers. Maintainer
feedback noted that Python control flow in a pipeline function runs during
compilation and should not be confused with runtime pipeline dynamism. Issue
[#11930](https://github.com/kubeflow/pipelines/issues/11930) narrows the need to
combining a compile-time-known set of outputs.

### Goals

1. Allow independent parameter or artifact outputs to feed one compatible
   `List[...]` component input.
2. Preserve the order provided by the pipeline author.
3. Resolve parameter list members with their types instead of by textual
   substitution.
4. Infer a dependency from the consumer to every producer.
5. Use ordinary Python list syntax for a compile-time-known list of channels.
6. Leave `dsl.Collected` dedicated to `dsl.ParallelFor` collection.
7. Continue to compile every list argument that compiles today.
8. Support remote execution and local execution.

### Non-Goals

1. Constructing or changing the pipeline graph at runtime.
2. Selecting an unknown number of producers from runtime data.
3. Replacing `dsl.ParallelFor`.
4. Combining incompatible parameter or artifact types.
5. Typed resolution of channels nested inside strings, dictionaries, or inner
   lists.
6. Supporting static lists as pipeline outputs in the initial implementation.
7. Allowing Python or container components to produce `List[Artifact]`
   outputs. Dynamically sized component-produced artifact lists require a
   separate executor and launcher output protocol.

## Proposal

### SDK User Experience

The proposed syntax directly expresses the request in issue #11930:

```python
@dsl.pipeline
def pipeline():
    models = []
    for trainer in [train_svc, train_xgb, train_lr]:
        models.append(trainer().output)

    evaluate_models(models=models)
```

The Python loop executes while compiling the pipeline. The submitted graph
contains three concrete producer tasks and one consumer task.

Producers can also be declared explicitly:

```python
@dsl.pipeline
def pipeline():
    svc = train_svc()
    xgb = train_xgb()
    lr = train_lr()

    evaluate_models(
        models=[svc.output, xgb.output, lr.output],
    )
```

The same API supports parameter outputs, which may be combined with constants:

```python
select_threshold(candidates=[tuned.output, baseline.output, 0.5])
```

### Behavior

The compiler classifies a list argument by its top-level members and the
destination component input:

| Expression | Lowering |
| --- | --- |
| `values=["a", "b"]` | Existing constant list parameter |
| `values=[task_a.output, task_b.output]` | Static parameter list |
| `values=[task_a.output, "b"]` | Static parameter list with a constant item |
| `models=[task_a.output, task_b.output]` | Static artifact list |
| `models=[task.output]` | One-element static artifact list |
| `values=[f"{task.output}-suffix"]` | Existing placeholder lowering |
| `dsl.Collected(task.output)` | Existing `ParallelFor` collection |

A list containing no channels, including an empty list, follows existing
literal-list behavior.

A list targeting a compatible list-typed input is a static list when it
contains at least one channel and every member is either:

- a scalar pipeline channel, or
- for parameter lists, an ordinary value that contains no channels.

Static list channel members must:

- be independently valid scalar references at the consumer's control-flow
  scope;
- all be parameters or all be artifacts; and
- for a typed `List[T]` destination, be compatible with `T` under the same rule
  used for scalar inputs.

Constant members are emitted as typed values in their authored position. As
with existing constant lists, they are not checked against `T`. An untyped
`List` destination performs no element check. Artifact lists cannot contain
constants; such lists are already rejected.

Any other list containing parameter channels keeps the existing placeholder
lowering and compiles as it does today. Such lists include:

- channels embedded in strings, dictionaries, or inner lists;
- list-valued parameter channels;
- `dsl.Collected` members; and
- channel members that are incompatible with `T`.

The compiler emits a warning recommending the typed form. Turning this
warning into an error would be a separate breaking change. Artifact channels
passed in a list to a `List` parameter input also keep this lowering and
warning. Lists with `dsl.OneOf` members, and lists bound to artifact-list inputs
that are not valid static artifact lists, remain rejected as they are today.

Existing control-flow restrictions apply to every member independently. A
producer in the consumer's current loop iteration and an outer-to-inner
broadcast are valid. Inner-to-outer and sibling-loop references are not static
fan-in and are rejected, as are existing illegal escapes from `dsl.If` and
`dsl.ExitHandler`. Parameter selectors from `LoopArgumentVariable` are retained
on the corresponding list item.

### Backward Compatibility and Migration

This feature will ship as a coordinated SDK, pipeline specification, backend,
and local execution change in KFP v3.

Existing compiled pipeline specifications require no migration. Specifications
containing placeholder-lowered lists remain valid and execute as they do today.

Existing pipeline source continues to compile:

- `dsl.Collected(task.output)` remains unchanged;
- scalar inputs and Python lists containing only ordinary values are unchanged;
- every list argument that compiles today continues to compile; and
- component interfaces continue to use `List[T]` and
  `Input[List[ArtifactType]]`.

Recompiling an affected pipeline can require component changes. A parameter
list that contains at least one scalar channel, and whose other members are
constants, is lowered to typed list items. Its channel elements are passed as
typed values rather than textually substituted strings. For example, a number
arrives as a number, so a component that calls `int(value, 10)` on such an
element raises `TypeError`. Such a component must accept the declared element
type. Lists containing only constants are unaffected.

Pipelines that use the new list variants require a backend that supports them.
An older API server rejects them during upload because pipeline specifications
are parsed without discarding unknown fields. The release notes must state the
minimum backend version. Users who must target an older backend can keep using
an older SDK.

## Design Details

### Pipeline Specification

Each task input currently identifies one source, such as an upstream task output
or a parent component input. Static fan-in requires one task input to retain an
ordered set of those references.

Add list variants to the existing task-input definitions. List items use
non-recursive scalar reference messages so directly submitted pipeline
specifications cannot express nested lists or unrelated input kinds:

```protobuf
message InputArtifactSpec {
  message ArtifactListItemSpec {
    oneof kind {
      TaskOutputArtifactSpec task_output_artifact = 1;
      string component_input_artifact = 2;
    }
  }

  message ArtifactListSpec {
    repeated ArtifactListItemSpec items = 1;
  }

  oneof kind {
    // Existing kinds omitted.
    ArtifactListSpec artifact_list = 6;
  }
}

message InputParameterSpec {
  message ParameterListItemSpec {
    oneof kind {
      TaskOutputParameterSpec task_output_parameter = 1;
      string component_input_parameter = 2;
      google.protobuf.Value constant = 4;
    }

    string parameter_expression_selector = 3;
  }

  message ParameterListSpec {
    repeated ParameterListItemSpec items = 1;
  }

  oneof kind {
    // Existing kinds omitted.
    ParameterListSpec parameter_list = 6;
  }
}
```

The item messages intentionally exclude runtime pipeline parameters,
task-final-status inputs, nested list variants, and list-valued source
references. A parameter `constant` item is appended as authored, including
when it is itself a list or struct value; it is never flattened. A parameter
item selector is evaluated before the selected value is appended to the result
and is invalid on a `constant` item. Because a selector can extract a list or
struct from a scalar `STRING` source, and its result is known only at runtime,
the driver fails the task when a resolved reference item, after any selector,
is a list or struct value. The outer
`InputParameterSpec.parameter_expression_selector` is invalid when
`parameter_list` is selected.

A shared semantic validator runs for every pipeline-spec ingestion path before
driver execution. It verifies that:

- the destination input exists;
- `parameter_list` targets a `LIST` parameter and contains at least one
  reference item;
- `artifact_list` targets an artifact input with `is_artifact_list = true`;
- every reference item is scalar and valid at the consumer's control-flow
  scope; and
- all artifact sources are schema-compatible with the destination.

The pipeline IR does not retain the element type of `List[T]` parameters, so
backend validation cannot recover or enforce `T`. The SDK continues to perform
the stronger source-language type check.

### SDK and Backend

The SDK compiler inspects task arguments before literal conversion. For a
static list, it validates the destination and members, registers every channel
as an input of the consumer, and emits the ordered list with constants in their
authored positions. A list containing only ordinary Python values continues
through the existing constant-list path. Any other list containing channels
that targets a `List` parameter input continues through the existing
placeholder lowering and emits a warning.

Channel discovery and control-flow validation apply to every member
independently, including channels surfaced through parent DAG boundaries. The
backend compiler adds every referenced producer as an implicit dependency. At
runtime, the driver resolves each reference item through the existing scalar
input paths, copies each constant item, and produces an ordered parameter list
or artifact list.

KFP v3 stores artifacts and task relationships in the native KFP task and
artifact APIs rather than ML Metadata. Static artifact lists must preserve
authored order and duplicates across nested DAG boundaries without changing the
`ArtifactTask` API or database schema. Two list items can resolve to the same
artifact ID, either because the same output is repeated or because separate
tasks share an artifact, such as two importers of the same URI with
`reimport=False`. The compiled pipeline specification already records the
order, so the resolver keeps every item.
The driver therefore builds a list consumer's executor input from the list
items in specification order. When a nested DAG forwards a list input, the
driver follows the component-input bindings up through parent DAG task
specifications to the original list and resolves its items in the scope that
defined it. Task relationships record each distinct member once, so the run API
does not define list order or repetition; the pipeline specification does.
Loop collection continues to use its existing iteration identity.

### KFP Local Considerations

The SDK's `kfp.local` orchestrator resolves the new task-input variants using
the same ordering and constant handling as the remote driver. Both parameter
and artifact static lists must work with local pipeline execution.

[KEP-15214](../15214-kfp-local/README.md) proposes a KFP-owned local runtime
that reuses the driver and launcher and may replace `kfp.local` in KFP 3.0.
Remote list resolution therefore belongs in the shared driver resolver rather
than in workflow-engine-specific code, so that runtime inherits it without a
separate implementation.

### Frontend Considerations

The generated TypeScript pipeline-spec bindings must be regenerated for the new
input variants. Static graph parsing must inspect each parameter-list and
artifact-list item so every producer is connected to the consumer. Artifact
members retain the existing producer-to-artifact-to-consumer visualization.
The graph represents unique dependencies rather than rendering overlapping
edges for repeated members. Artifact edge IDs include the producer task, output
key, consumer task, and consumer input name. Selecting the consumer shows the
ordered input binding, including repeated members, per-item selectors, and
constant values, so a list such as `[a, b, a]` remains inspectable without
adding a synthetic runtime node for the Python list.

Static lists do not add a pipeline-level runtime input or change the run
creation experience.

### Test Plan

SDK tests will cover unchanged constant lists and `dsl.Collected` behavior,
parameter and artifact static lists, constant items in parameter lists,
one-element lists, ordering, duplicates, nested DAG boundaries, and invalid
lists. Compatibility tests will verify that lists using today's placeholder
lowering compile to the same IR and emit the warning. These include embedded
channels, list-valued channels, `dsl.Collected` members, artifact channels, and
channel members incompatible with `T`. Invalid cases include constants or
parameter channels in artifact lists and `dsl.OneOf` members. Control-flow tests
will cover same-iteration, outer-to-inner, inner-to-outer, sibling-loop,
`dsl.If`, and `dsl.ExitHandler` references, including per-item parameter
selectors.

Backend tests will cover direct-IR validation for unsupported item kinds,
selectors on constant items, selectors that resolve to list or struct
values, missing or scalar destinations, incompatible
artifact schemas, dependency inference, and ordered resolution. Resolution
tests will verify that numbers, booleans, and strings containing quotes or
backslashes keep their types and values. A nested remote artifact regression
will verify exact count, order, and duplicates with `[a, b, a]` in the
consumer's executor input. `kfp.local` tests will execute both input kinds.

Frontend tests will use multiple producers with the same output key and a
repeated member, verifying every unique dependency edge and the exact ordered
binding, including constant values, in task details.

An integration test will execute the issue #11930 example with three independent
model trainers and one `Input[List[Model]]` evaluator.

## Drawbacks

1. Python list handling depends on whether its members are ordinary values,
   scalar pipeline channels, or values with embedded channels.
2. Two lowerings coexist for parameter lists until the placeholder lowering
   warning can become an error in a future breaking release.
3. Recompiled pipelines that use static parameter lists require an upgraded
   backend, and their channel elements arrive as typed values.
4. The feature requires coordinated SDK, pipeline specification, backend, and
   local execution changes.

## Alternatives

### Extend `dsl.Collected`

```python
evaluate_models(
    models=dsl.Collected(svc.output, xgb.output, lr.output),
)
```

This provides an explicit DSL marker without introducing a new class. However,
`dsl.Collected` currently means runtime aggregation of one output across
`dsl.ParallelFor` iterations. Extending it would make its behavior depend on
constructor shape:

```python
dsl.Collected(channel)    # Loop collection.
dsl.Collected([channel])  # One-element static fan-in.
```

That distinction is subtle for pipeline authors and code-generating agents.
Keeping `dsl.Collected` loop-specific provides a smaller and clearer authoring
contract.

### Introduce a New `FanIn` or `UnionChannel` API

```python
evaluate_models(
    models=dsl.FanIn(svc.output, xgb.output, lr.output),
)
```

A dedicated API is unambiguous and leaves `dsl.Collected` unchanged. However,
it introduces another DSL concept for a value already represented naturally by
a Python list and a `List[T]` component input. The initial feature has no
runtime assembly policy that requires a separate object.

A dedicated construct may be appropriate in the future if collection gains
semantics that Python list syntax cannot express, such as flattening a
list-valued channel, omitting missing conditional members, or applying a
minimum-success policy. Those behaviors are outside this KEP.

### Reject Lists That Are Not Static Lists

Rejecting mixed constant and channel lists, list-valued channels, and other
forms that cannot be represented as typed items would give one strict rule.
However, those lists compile today through placeholder lowering, and rejecting
them would break existing pipelines. Constant items cover the common mixed
case with typed semantics. The remaining forms keep their existing behavior
with a warning.

### Keep Placeholder Lowering for Parameter Lists

Only artifact lists would need new IR. However, placeholder lowering loses
member types, produces invalid JSON for some values, behaves inconsistently for
container components, and records placeholders instead of resolved inputs.

### Continue Using Separate Inputs

Separate inputs work today but couple component signatures to a fixed number of
producers and do not support reusable list-consuming components.

## Implementation History

- 2024-12-30: Related iterable channel request discussed in issue #10840.
- 2025-06-26: Static multi-producer fan-in requested in issue #11930.
- 2026-08-15: Initial KEP proposed for KFP v3.
- 2026-10-13: Revised to use Python list syntax instead of `dsl.Collected`.
- 2026-12-02: Added typed constant items and compatibility with existing
  placeholder-lowered lists.
