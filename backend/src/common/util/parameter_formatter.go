// Copyright 2018 The Kubeflow Authors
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

package util

import (
	"fmt"
	"strings"
	"time"

	"github.com/golang/glog"
	"github.com/lestrrat-go/strftime"
)

const (
	runUUIDExpression       = "[[RunUUID]]"
	scheduledTimeExpression = "[[ScheduledTime]]"
	currentTimeExpression   = "[[CurrentTime]]"
	IndexExpression         = "[[Index]]"
	scheduledTimePrefix     = "[[ScheduledTime."
	currentTimePrefix       = "[[CurrentTime."
	defaultTimeFormat       = "20060102150405"
	suffix                  = "]]"

	scheduledTimePrefix2 = "{{$.scheduledTime.strftime('"
	currentTimePrefix2   = "{{$.currentTime.strftime('"
	suffix2              = "')}}"
)

const (
	disabledField = -1
)

// ParameterFormatter is an object that substitutes specific strings
// in workflow parameters by information about the workflow execution (time at
// which the workflow was started, time at which the workflow was scheduled, etc.)
type ParameterFormatter struct {
	runUUID        string
	scheduledEpoch int64
	nowEpoch       int64
	index          int64
}

// NewRunParameterFormatter returns a new ParameterFormatter to substitute run macros.
func NewRunParameterFormatter(runUUID string, runAt int64) *ParameterFormatter {
	return &ParameterFormatter{
		runUUID:        runUUID,
		nowEpoch:       runAt,
		scheduledEpoch: disabledField,
		index:          disabledField,
	}
}

// NewSWFParameterFormatter returns a new ParameterFormatter to substitute recurring run macros.
func NewSWFParameterFormatter(runUUID string, scheduledEpoch int64, nowEpoch int64,
	index int64,
) *ParameterFormatter {
	return &ParameterFormatter{
		runUUID:        runUUID,
		scheduledEpoch: scheduledEpoch,
		nowEpoch:       nowEpoch,
		index:          index,
	}
}

func (p *ParameterFormatter) FormatWorkflowParameters(
	parameters map[string]string,
) map[string]string {
	result := make(map[string]string)
	for key, value := range parameters {
		formatted := p.Format(value)
		result[key] = formatted
	}
	return result
}

// Format substitutes special strings in the provided string. A special string
// is [[...]] or {{$....}}: it ends at the first closing brackets after its
// opening brackets and does not span lines.
//
// Parameter values come from API requests and can be large, so the string is
// scanned once and the result is built along the way. Substituting the special
// strings one at a time in the whole string, or searching the rest of the line
// for the closing brackets of each opening that has none, is quadratic.
func (p *ParameterFormatter) Format(s string) string {
	if !strings.Contains(s, "[[") && !strings.Contains(s, "{{$.") {
		return s
	}
	var result strings.Builder
	result.Grow(len(s))

	for line := range strings.SplitAfterSeq(s, "\n") {
		// An opening is closed only if it precedes the last closing of the line.
		lastSquare := strings.LastIndex(line, "]]")
		lastCurly := strings.LastIndex(line, "}}")

		copied := 0
		for i := 0; i < len(line); {
			var body int
			var closing string
			switch {
			case strings.HasPrefix(line[i:], "[[") && i+len("[[") <= lastSquare:
				body, closing = i+len("[["), "]]"
			case strings.HasPrefix(line[i:], "{{$.") && i+len("{{$.") <= lastCurly:
				body, closing = i+len("{{$."), "}}"
			default:
				i++
				continue
			}
			end := body + strings.Index(line[body:], closing) + len(closing)

			result.WriteString(line[copied:i])
			result.WriteString(p.createSubstitutes(line[i:end]))
			copied, i = end, end
		}
		result.WriteString(line[copied:])
	}

	return result.String()
}

func (p *ParameterFormatter) createSubstitutes(match string) string {
	// First ensure that the corresponding field is valid, then attempt to substitute
	if len(p.runUUID) > 0 && strings.HasPrefix(match, runUUIDExpression) {
		return p.runUUID
	} else if p.scheduledEpoch != disabledField && strings.HasPrefix(match, scheduledTimeExpression) {
		return time.Unix(p.scheduledEpoch, 0).UTC().Format(defaultTimeFormat)
	} else if p.nowEpoch != disabledField && strings.HasPrefix(match, currentTimeExpression) {
		return time.Unix(p.nowEpoch, 0).UTC().Format(defaultTimeFormat)
	} else if p.index != disabledField && strings.HasPrefix(match, IndexExpression) {
		return fmt.Sprintf("%v", p.index)
	} else if p.scheduledEpoch != disabledField && strings.HasPrefix(match, scheduledTimePrefix) {
		match = strings.Replace(match, scheduledTimePrefix, "", 1)
		match = strings.Replace(match, suffix, "", 1)
		return time.Unix(p.scheduledEpoch, 0).UTC().Format(match)
	} else if p.nowEpoch != disabledField && strings.HasPrefix(match, currentTimePrefix) {
		match = strings.Replace(match, currentTimePrefix, "", 1)
		match = strings.Replace(match, suffix, "", 1)
		return time.Unix(p.nowEpoch, 0).UTC().Format(match)
	} else if p.scheduledEpoch != disabledField && strings.HasPrefix(match, scheduledTimePrefix2) {
		return formatTimeParameter(match, scheduledTimePrefix2, p.scheduledEpoch)
	} else if p.nowEpoch != disabledField && strings.HasPrefix(match, currentTimePrefix2) {
		return formatTimeParameter(match, currentTimePrefix2, p.nowEpoch)
	}
	return match
}

func formatTimeParameter(match, prefix string, epoch int64) string {
	layout := strings.TrimSuffix(strings.TrimPrefix(match, prefix), suffix2)
	// Each layout is used once. Format directly to avoid building a reusable formatter.
	when := time.Unix(epoch, 0).UTC()
	layout = preserveDayPadding(layout, when)
	value, err := strftime.Format(layout, when, strftime.WithUnixSeconds('s'))
	if err != nil {
		glog.Errorf("Could not format time parameter: %v", err)
		return match
	}
	return value
}

// strftime.New joined literal underscores with Go layouts starting in "_2"
// (%e and %v) or "2006" (%Y and %F). Go reads the resulting "__2" as the
// space-padded day of year, even when it consumes the first digit of a year.
func preserveDayPadding(layout string, when time.Time) string {
	if !strings.Contains(layout, "_%") {
		return layout
	}
	var result strings.Builder
	copied := 0
	for start := 0; start < len(layout); {
		offset := strings.IndexByte(layout[start:], '%')
		if offset < 0 {
			break
		}
		i := start + offset
		spec := i + 1
		if spec < len(layout) && (layout[spec] == '-' || layout[spec] == '#') {
			spec++
		}
		if spec >= len(layout) {
			break
		}
		literal := layout[start:i]
		start = spec + 1
		var underscores, replacement string
		switch layout[i:start] {
		case "%e":
			underscores, replacement = "_", "__2"
		case "%v", "%-v", "%#v":
			underscores, replacement = "_", "__2-Jan-2006"
		case "%Y":
			underscores, replacement = "__", "__2006"
		case "%F", "%-F", "%#F":
			underscores, replacement = "__", "__2006-01-02"
		default:
			continue
		}
		if !strings.HasSuffix(literal, underscores) {
			continue
		}
		// The library kept literals containing Go layout tokens separate.
		if strings.ContainsAny(literal, "0123456789") || strings.Contains(literal, "Mon") ||
			strings.Contains(literal, "Jan") || strings.Contains(literal, "MST") ||
			strings.Contains(literal, "PM") || strings.Contains(literal, "pm") {
			continue
		}
		result.WriteString(layout[copied : i-len(underscores)])
		result.WriteString(when.Format(replacement))
		copied = start
	}
	if copied == 0 {
		return layout
	}
	result.WriteString(layout[copied:])
	return result.String()
}
