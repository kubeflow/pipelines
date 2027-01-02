// Copyright 2021 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package expression

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker/decls"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/interpreter/functions"
	"github.com/kubeflow/pipelines/api/v2alpha1/go/pipelinespec"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	exprpb "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	parseJsonCelOverloadID = "parse_json"
)

type Expr struct {
	selectEnv    *cel.Env
	conditionEnv *cel.Env
}

func New() (*Expr, error) {
	selectEnv, err := cel.NewEnv(
		cel.DeclareContextProto(new(structpb.Value).ProtoReflect().Descriptor()),
		cel.Declarations(
			decls.NewFunction("parseJson",
				decls.NewOverload(
					parseJsonCelOverloadID,
					[]*exprpb.Type{decls.String},
					decls.Dyn,
				),
			),
		),
	)
	if err != nil {
		return nil, err
	}
	conditionEnv, err := cel.NewEnv(
		cel.DeclareContextProto((new(pipelinespec.ExecutorInput).ProtoReflect().Descriptor())),
		cel.Declarations(
			decls.NewFunction("parseJson",
				decls.NewOverload(
					parseJsonCelOverloadID,
					[]*exprpb.Type{decls.String},
					decls.Dyn,
				),
			),
		),
	)
	if err != nil {
		return nil, err
	}
	return &Expr{selectEnv: selectEnv, conditionEnv: conditionEnv}, nil
}

const maxErrorExpressionLength = 200

// Truncate shortens text to 200 bytes, on a UTF-8 boundary, for use in an
// error message.
func Truncate(text string) string {
	if len(text) <= maxErrorExpressionLength {
		return text
	}
	cut := maxErrorExpressionLength
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

// compileError keeps CEL's message, which repeats the source line with a caret
// under the error, only for short expressions. For long ones it keeps the
// position and message of each error.
func compileError(expr string, issues *cel.Issues) error {
	if len(expr) <= maxErrorExpressionLength {
		return issues.Err()
	}
	var msgs []string
	for _, issue := range issues.Errors() {
		msgs = append(msgs, fmt.Sprintf("ERROR: %d:%d: %s", issue.Location.Line(), issue.Location.Column()+1, issue.Message))
	}
	return errors.New(Truncate(strings.Join(msgs, "\n")))
}

// evalError shortens CEL's message, which can repeat input data, e.g. a
// missing map key.
func evalError(err error) error {
	if msg := err.Error(); len(msg) > maxErrorExpressionLength {
		return fmt.Errorf("evaluation error: %s", Truncate(msg))
	}
	return fmt.Errorf("evaluation error: %w", err)
}

// Select from a protobuf.Value using a CEL expression.
// Fields of protobuf.Value can be directly referenced in the select expression.
func (e *Expr) Select(v *structpb.Value, expr string) (*structpb.Value, error) {
	ast, issues := e.selectEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return nil, compileError(expr, issues)
	}
	program, err := e.selectEnv.Program(ast, cel.Functions(
		&functions.Overload{
			Operator: parseJsonCelOverloadID,
			Unary:    celParseJson,
		},
	))
	if err != nil {
		return nil, err
	}
	// Add the protobuf.Value field that is set.
	// TODO(Bobgy): should we add unset fields as default values?
	fields, err := msgToCELMap(v, true)
	if err != nil {
		return nil, err
	}
	if v != nil {
		// TODO(Bobgy): discuss whether we need to remove this.
		// We always allow accessing the value as string_value, it gets JSON serialized version of the value.
		text, err := util.PBValueToText(v)
		if err != nil {
			return nil, err
		}
		fields["string_value"] = text
	}
	result, _, err := program.Eval(fields)
	if err != nil {
		return nil, evalError(err)
	}
	raw := result.Value()
	if _, isProtoMessage := raw.(proto.Message); isProtoMessage {
		switch v := raw.(type) {
		case *structpb.ListValue:
			return structpb.NewListValue(v), nil
		case *structpb.NullValue:
			return structpb.NewNullValue(), nil
		case *structpb.Struct:
			return structpb.NewStructValue(v), nil
		default:
			return nil, fmt.Errorf("failed to convert result to protobuf.Value: unsupported type %T", v)
		}
	}
	resultVal, err := structpb.NewValue(raw)
	if err == nil {
		return resultVal, nil
	}
	// structpb.NewValue rejects lists and maps that hold CEL values, e.g. the
	// results of map() and filter(), so let CEL convert those. Results that
	// already convert keep the path above, and so keep their encoding.
	switch result.(type) {
	case traits.Lister, traits.Mapper:
		native, convErr := result.ConvertToNative(reflect.TypeOf(&structpb.Value{}))
		if convErr != nil {
			return nil, fmt.Errorf("failed to convert result to protobuf.Value: %w", convErr)
		}
		if value, ok := native.(*structpb.Value); ok {
			return value, nil
		}
	}
	return nil, fmt.Errorf("failed to convert result to protobuf.Value: %w", err)
}

// Condition evaluates condition expression against executor input, it returns
// whether the task should run. Fields of ExecutorInput can be directly referred
// in condition.
// When this returns:
// * true -> run the task
// * false -> skip the task
func (e *Expr) Condition(input *pipelinespec.ExecutorInput, condition string) (bool, error) {
	ast, issues := e.conditionEnv.Compile(condition)
	if issues != nil && issues.Err() != nil {
		return false, fmt.Errorf("trigger condition %q: %w", Truncate(condition), compileError(condition, issues))
	}
	program, err := e.conditionEnv.Program(ast, cel.Functions(
		&functions.Overload{
			Operator: parseJsonCelOverloadID,
			Unary:    celParseJson,
		},
	))
	if err != nil {
		return false, fmt.Errorf("trigger condition %q: %w", Truncate(condition), err)
	}
	fields, err := msgToCELMap(input, false)
	if err != nil {
		return false, fmt.Errorf("trigger condition %q: %w", Truncate(condition), err)
	}
	result, _, err := program.Eval(fields)
	if err != nil {
		return false, fmt.Errorf("trigger condition %q: %w", Truncate(condition), evalError(err))
	}
	raw := result.Value()
	res, isBool := raw.(bool)
	if !isBool {
		return false, fmt.Errorf("trigger condition %q: return type is not bool, got %s", Truncate(condition), result.Type().TypeName())
	}
	return res, nil
}

// celParseJson is a CEL custom function to parse JSON from string.
func celParseJson(arg ref.Val) ref.Val {
	if arg.Type() != types.StringType {
		return types.MaybeNoSuchOverloadErr(arg)
	}
	str, ok := arg.Value().(string)
	if !ok {
		return types.NewErr("bug: arg is string type, but cannot convert")
	}
	var result interface{}
	err := json.Unmarshal([]byte(str), &result)
	if err != nil {
		return types.NewErr("%s", fmt.Sprintf("failed to unmarshal JSON: %s", err.Error()))
	}
	return types.DefaultTypeAdapter.NativeToValue(result)
}

// Convert a proto message into a map[string]interface{} for CEL.
func msgToCELMap(m proto.Message, skipUnsetFields bool) (map[string]interface{}, error) {
	vars := make(map[string]interface{})
	if m == nil {
		return vars, nil
	}

	reg, err := types.NewRegistry(m)
	if err != nil {
		return nil, err
	}

	msgReflect := m.ProtoReflect()
	msgDescriptor := msgReflect.Descriptor()
	pbRef := m.ProtoReflect()
	typeName := string(pbRef.Descriptor().FullName())
	fields := msgDescriptor.Fields()

	for i := 0; i < msgDescriptor.Fields().Len(); i++ {
		field := fields.Get(i)
		sft, found := reg.FindStructFieldType(typeName, field.TextName())
		if !found {
			return nil, fmt.Errorf("no such field: %s", field.TextName())
		}

		fieldVal, err := sft.GetFrom(m)
		if err != nil {
			return nil, err
		}

		if sft.IsSet(m) || !skipUnsetFields {
			fieldName := field.TextName()
			vars[fieldName] = fieldVal
		}
	}
	return vars, nil
}
