// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mlmd

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

func equalMigrationJSON(actual, expected string) bool {
	left, ok := decodeMigrationJSON(actual)
	if !ok {
		return false
	}
	right, ok := decodeMigrationJSON(expected)
	return ok && reflect.DeepEqual(left, right)
}

func decodeMigrationJSON(document string) (any, bool) {
	if !json.Valid([]byte(document)) || !utf8.ValidString(document) || !validJSONSurrogates(document) {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	value, err := readMigrationJSON(decoder)
	return value, err == nil
}

func readMigrationJSON(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key := keyToken.(string) // The decoder enforces string object keys.
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate JSON object key")
			}
			value, err := readMigrationJSON(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		_, err := decoder.Token()
		return object, err
	case json.Delim('['):
		var array []any
		for decoder.More() {
			value, err := readMigrationJSON(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		_, err := decoder.Token()
		return array, err
	default:
		if number, ok := token.(json.Number); ok {
			return normalizeMigrationJSONNumber(number), nil
		}
		return token, nil
	}
}

// Compare decimal values exactly without expanding large exponents.
func normalizeMigrationJSONNumber(number json.Number) json.Number {
	mantissa, exponentText, hasExponent := strings.Cut(strings.ToLower(string(number)), "e")
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0"
	}
	significant := strings.TrimRight(digits, "0")
	var exponent big.Int
	if hasExponent {
		exponent.SetString(exponentText, 10) // The decoder has validated the number.
	}
	exponent.Add(&exponent, big.NewInt(int64(len(digits)-len(significant)-len(fraction))))
	if negative {
		significant = "-" + significant
	}
	return json.Number(significant + "e" + exponent.String())
}

// encoding/json replaces unpaired surrogates with U+FFFD. Reject them before
// comparison so a damaged value cannot match a literal replacement character.
func validJSONSurrogates(document string) bool {
	for len(document) > 0 {
		_, escape, found := strings.Cut(document, `\`)
		if !found {
			return true
		}
		if len(escape) == 0 {
			return false
		}
		document = escape[1:]
		if escape[0] != 'u' {
			continue
		}
		if len(document) < 4 {
			return false
		}
		unit, err := strconv.ParseUint(document[:4], 16, 16)
		if err != nil || 0xdc00 <= unit && unit <= 0xdfff {
			return false
		}
		document = document[4:]
		if 0xd800 <= unit && unit <= 0xdbff {
			if !strings.HasPrefix(document, `\u`) || len(document) < 6 {
				return false
			}
			low, err := strconv.ParseUint(document[2:6], 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			document = document[6:]
		}
	}
	return true
}
