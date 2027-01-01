// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"encoding/json"
	"io"
	"reflect"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func newGatewayMux(matcher runtime.HeaderMatcherFunc, marshaler runtime.Marshaler) *runtime.ServeMux {
	if m, ok := marshaler.(*runtime.JSONPb); ok {
		marshaler = gatewayJSON{m}
	}
	return runtime.NewServeMux(
		// Route the same HTTP method that upstream authorization evaluated.
		runtime.WithDisableHTTPMethodOverride(),
		runtime.WithDisablePathLengthFallback(),
		runtime.WithIncomingHeaderMatcher(matcher),
		runtime.WithMarshalerOption(runtime.MIMEWildcard, marshaler),
	)
}

type gatewayJSON struct{ *runtime.JSONPb }

func (m gatewayJSON) NewDecoder(r io.Reader) runtime.Decoder {
	return gatewayDecoder{runtime.DecoderWrapper{Decoder: json.NewDecoder(r), UnmarshalOptions: m.UnmarshalOptions}}
}

// Keep Token and the non-message decoder used by generated gateway handlers.
type gatewayDecoder struct{ runtime.DecoderWrapper }

func (d gatewayDecoder) Decode(dst any) error {
	message, ok := dst.(proto.Message)
	if !ok {
		// A body mapped to a message field (for example CreateRunRequest.Run)
		// passes the address of that field, which may still be nil.
		field := reflect.Indirect(reflect.ValueOf(dst))
		if field.Kind() != reflect.Pointer || !field.CanSet() || !field.Type().Implements(reflect.TypeFor[proto.Message]()) {
			return d.DecoderWrapper.Decode(dst)
		}
		if field.IsNil() {
			field.Set(reflect.New(field.Type().Elem()))
		}
		message = field.Interface().(proto.Message)
	}
	return d.Decoder.Decode(&requestMessage{message, d.UnmarshalOptions})
}

type requestMessage struct {
	message proto.Message
	options protojson.UnmarshalOptions
}

// UnmarshalJSON borrows the decoder buffer for this call. Decoding through
// json.RawMessage would copy the entire value before protojson reads it.
func (m *requestMessage) UnmarshalJSON(data []byte) error {
	return m.options.Unmarshal(data, m.message)
}
