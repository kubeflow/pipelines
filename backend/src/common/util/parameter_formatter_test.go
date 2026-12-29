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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lestrrat-go/strftime"
	"github.com/stretchr/testify/assert"
)

func TestParameterFormatter_Format(t *testing.T) {
	formatter := NewSWFParameterFormatter(
		"some-run-uuid",
		25, /* scheduled time */
		26, /* current time */
		27 /* index */)

	// Test [[RunUUID]] substitution
	assert.Equal(t, "FOO some-run-uuid FOO", formatter.Format("FOO [[RunUUID]] FOO"))

	// Test [[ScheduledTime]] substitution
	assert.Equal(t, "FOO 19700101000025 FOO", formatter.Format("FOO [[ScheduledTime]] FOO"))

	// Test [[CurrentTime]] substitution
	assert.Equal(t, "FOO 19700101000026 FOO", formatter.Format("FOO [[CurrentTime]] FOO"))

	// Test [[Index]]
	assert.Equal(t, "FOO 27 FOO", formatter.Format("FOO [[Index]] FOO"))

	// Test [[ScheduledTime.15-04-05]] substitution
	assert.Equal(t, "FOO 00-00-25 FOO", formatter.Format("FOO [[ScheduledTime.15-04-05]] FOO"))

	// Test [[CurrentTime.15-04-05]] substitution
	assert.Equal(t, "FOO 00-00-26 FOO", formatter.Format("FOO [[CurrentTime.15-04-05]] FOO"))

	// Test multiple substitution
	assert.Equal(t, "19700101000025 some-run-uuid 19700101000025 27", formatter.Format("[[ScheduledTime]] [[RunUUID]] [[ScheduledTime]] [[Index]]"))

	// Test no substitution
	assert.Equal(t, "FOO FOO FOO", formatter.Format("FOO FOO FOO"))

	// Test empty string
	assert.Equal(t, "", formatter.Format(""))

	// Test modern time formatters
	assert.Equal(t, "FOO 1970-01-01 00:00:25 FOO", formatter.Format("FOO {{$.scheduledTime.strftime('%Y-%m-%d %H:%M:%S')}} FOO"))
	assert.Equal(t, "FOO 1970-01-01 00:00:26 FOO", formatter.Format("FOO {{$.currentTime.strftime('%Y-%m-%d %H:%M:%S')}} FOO"))
}

func TestNewRunParameterFormatter(t *testing.T) {
	runUUID := "run-abc-123"
	runAt := int64(1609459200) // 2021-01-01 00:00:00 UTC
	formatter := NewRunParameterFormatter(runUUID, runAt)

	// RunUUID substitution works
	result := formatter.Format("prefix-[[RunUUID]]-suffix")
	assert.Equal(t, "prefix-run-abc-123-suffix", result)

	// CurrentTime substitution works
	result = formatter.Format("time-[[CurrentTime]]")
	assert.Equal(t, "time-20210101000000", result)

	// ScheduledTime is disabled, so it should not be substituted
	result = formatter.Format("sched-[[ScheduledTime]]")
	assert.Equal(t, "sched-[[ScheduledTime]]", result)

	// Index is disabled, so it should not be substituted
	result = formatter.Format("idx-[[Index]]")
	assert.Equal(t, "idx-[[Index]]", result)
}

func TestFormatWorkflowParameters(t *testing.T) {
	formatter := NewSWFParameterFormatter("my-run-uuid", 1609459200, 1609545600, 3)

	parameters := map[string]string{
		"run_id":    "[[RunUUID]]",
		"scheduled": "[[ScheduledTime]]",
		"current":   "[[CurrentTime]]",
		"index":     "[[Index]]",
		"plain":     "no-substitution",
	}

	result := formatter.FormatWorkflowParameters(parameters)

	assert.Equal(t, "my-run-uuid", result["run_id"])
	assert.Equal(t, "20210101000000", result["scheduled"])
	assert.Equal(t, "20210102000000", result["current"])
	assert.Equal(t, "3", result["index"])
	assert.Equal(t, "no-substitution", result["plain"])
}

func TestFormatWorkflowParameters_EmptyMap(t *testing.T) {
	formatter := NewRunParameterFormatter("uuid", 1000)
	result := formatter.FormatWorkflowParameters(map[string]string{})
	assert.Empty(t, result)
}

func TestFormat_CustomTimeFormat_ScheduledTime(t *testing.T) {
	formatter := NewSWFParameterFormatter("uuid", 1609459200, 1609545600, 1)

	// Custom scheduled time format
	result := formatter.Format("[[ScheduledTime.2006-01-02]]")
	assert.Equal(t, "2021-01-01", result)

	// Custom current time format
	result = formatter.Format("[[CurrentTime.2006-01-02]]")
	assert.Equal(t, "2021-01-02", result)
}

func TestFormat_Strftime_UnixSeconds(t *testing.T) {
	formatter := NewSWFParameterFormatter("uuid", 1609459200, 1609545600, 1)

	// Strftime with %s for unix seconds (scheduled time)
	result := formatter.Format("{{$.scheduledTime.strftime('%s')}}")
	assert.Equal(t, "1609459200", result)

	// Strftime with %s for unix seconds (current time)
	result = formatter.Format("{{$.currentTime.strftime('%s')}}")
	assert.Equal(t, "1609545600", result)
}

func TestFormat_UnknownExpression(t *testing.T) {
	formatter := NewSWFParameterFormatter("uuid", 1609459200, 1609545600, 1)

	// Unknown [[expression]] falls through to the else branch
	result := formatter.Format("[[UnknownExpression]]")
	assert.Equal(t, "[[UnknownExpression]]", result)
}

func TestFormat_DisabledScheduledTime(t *testing.T) {
	// NewRunParameterFormatter disables ScheduledTime and Index
	formatter := NewRunParameterFormatter("uuid", 1609459200)

	// ScheduledTime prefix with custom format should not be substituted when disabled
	result := formatter.Format("[[ScheduledTime.2006-01-02]]")
	assert.Equal(t, "[[ScheduledTime.2006-01-02]]", result)

	// Strftime scheduledTime should not be substituted when disabled
	result = formatter.Format("{{$.scheduledTime.strftime('%Y')}}")
	assert.Equal(t, "{{$.scheduledTime.strftime('%Y')}}", result)
}

func TestParameterFormatter_Format_SpecialStringBounds(t *testing.T) {
	formatter := NewSWFParameterFormatter(
		"some-run-uuid",
		25, /* scheduled time */
		26, /* current time */
		27 /* index */)

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"adjacent", "[[Index]][[Index]]", "2727"},
		{"ends at the first closing", "[[Index]]]] {{$.currentTime.strftime('%S')}}}}", "27]] 26}}"},
		{"starts at the first opening", "[[ [[Index]] {{$. {{$.currentTime.strftime('%S')}}", "[[ [[Index]] {{$. {{$.currentTime.strftime('%S')}}"},
		{"unclosed [[ before a special string", "[[ {{$.currentTime.strftime('%S')}}", "[[ 26"},
		{"unclosed {{$. before a special string", "{{$. [[Index]]", "{{$. 27"},
		{"closing without opening", "]] }} [[Index]]", "]] }} 27"},
		{"does not span lines", "[[Index\n]] {{$.\n}} [[Index]]\n[[Index]]", "[[Index\n]] {{$.\n}} 27\n27"},
		{"substituted where it stands", "{{$.currentTime.strftime('[[RunUUID]]')}} [[RunUUID]]", "[[RunUUID]] some-run-uuid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, formatter.Format(test.input))
		})
	}
}

// Mixed, incomplete delimiters must not obscure later valid substitutions.
func TestParameterFormatter_Format_LargeValue(t *testing.T) {
	formatter := NewSWFParameterFormatter(
		"some-run-uuid",
		25, /* scheduled time */
		26, /* current time */
		27 /* index */)

	const repeats = 256

	assert.Equal(t,
		strings.Repeat("some-run-uuid", repeats),
		formatter.Format(strings.Repeat("[[RunUUID]]", repeats)))
	assert.Equal(t,
		strings.Repeat("{{$.27", repeats),
		formatter.Format(strings.Repeat("{{$.[[Index]]", repeats)))
	assert.Equal(t,
		strings.Repeat("[[26", repeats),
		formatter.Format(strings.Repeat("[[{{$.currentTime.strftime('%S')}}", repeats)))
}

func TestParameterFormatter_StrftimeCompatibility(t *testing.T) {
	formatter := NewSWFParameterFormatter("run", 946684800, 1735787045, 0)
	for _, tc := range []struct {
		layout, scheduled, current string
	}{
		{"%Y-%m-%dT%H:%M:%S%z", "2000-01-01T00:00:00+0000", "2025-01-02T03:04:05+0000"},
		{"%s %% %Z", "946684800 % UTC", "1735787045 % UTC"},
		{"", "", ""},
		{"report/年度", "report/年度", "report/年度"},
	} {
		input := "from={{$.scheduledTime.strftime('" + tc.layout + "')}} to={{$.currentTime.strftime('" + tc.layout + "')}}"
		assert.Equal(t, "from="+tc.scheduled+" to="+tc.current, formatter.Format(input))
	}
	for _, input := range []string{"{{$.scheduledTime.strftime('%Q')}}", "{{$.currentTime.strftime('bad%')}}"} {
		assert.Equal(t, input+" run", formatter.Format(input+" [[RunUUID]]"))
	}
}

func timeParameterLayout(size int) string {
	return strings.Repeat("metrics-%%/", size) + "%Y-%m-%d/%H-%M-%S"
}

func TestParameterFormatter_StrftimeAllocations(t *testing.T) {
	formatter := NewSWFParameterFormatter("run", 946684800, 1735787045, 0)
	layout := timeParameterLayout(16)
	for field, epoch := range map[string]int64{"scheduledTime": 946684800, "currentTime": 1735787045} {
		t.Run(field, func(t *testing.T) {
			input := "{{$." + field + ".strftime('" + layout + "')}}"
			when := time.Unix(epoch, 0).UTC()
			option := strftime.WithUnixSeconds('s')
			want, err := strftime.Format(layout, when, option)
			assert.NoError(t, err)
			assert.Equal(t, want, formatter.Format(input))

			// Compare with direct formatting so this check is independent of CPU speed.
			direct := testing.AllocsPerRun(50, func() { _, _ = strftime.Format(layout, when, option) })
			got := testing.AllocsPerRun(50, func() { formatter.Format(input) })
			// Allow space for extracting the layout and building the parameter.
			assert.LessOrEqual(t, got, direct+6)
		})
	}
}

func BenchmarkParameterFormatterStrftime(b *testing.B) {
	formatter := NewRunParameterFormatter("run", 1735787045)
	for _, size := range []int{1, 4, 16} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			input := "{{$.currentTime.strftime('" + timeParameterLayout(size) + "')}}"
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			for b.Loop() {
				formatter.Format(input)
			}
		})
	}
}

func TestParameterFormatter_StrftimeDayPadding(t *testing.T) {
	// Leap day and year end distinguish day of year from day of month.
	formatter := NewSWFParameterFormatter("run", 1709164800, 1767139200, 0)
	for _, tc := range []struct {
		layout, scheduled, current string
	}{
		{"report_%e", "report 60", "report365"},
		{"%Y_%e/%e", "2024 60/29", "2025365/31"},
		{"_%v", " 60-Feb-2024", "365-Dec-2025"},
		{"_%-v", " 60-Feb-2024", "365-Dec-2025"},
		{"_%#v", " 60-Feb-2024", "365-Dec-2025"},
		{"_%e_%e", " 60 60", "365365"},
		{"v2_%e", "v2_29", "v2_31"},
		{"Jan_%e", "Jan_29", "Jan_31"},
		{"_%%e", "_%e", "_%e"},
		{"%%_%e", "% 60", "%365"},
		{"_%-e", "_29", "_31"},
		{"__%Y", " 60024", "365025"},
		{"__%F", " 60024-02-29", "365025-12-31"},
		{"__%-F", " 60024-02-29", "365025-12-31"},
		{"__%#F", " 60024-02-29", "365025-12-31"},
		{"report___%Y_%e", "report_ 60024 60", "report_365025365"},
		{"_%Y", "_2024", "_2025"},
		{"_%F", "_2024-02-29", "_2025-12-31"},
		{"__%-Y", "__2024", "__2025"},
		{"__%#Y", "__2024", "__2025"},
		{"v2__%F", "v2__2024-02-29", "v2__2025-12-31"},
		{"Jan__%Y", "Jan__2024", "Jan__2025"},
		{"__%%Y", "__%Y", "__%Y"},
	} {
		t.Run(tc.layout, func(t *testing.T) {
			input := "{{$.scheduledTime.strftime('" + tc.layout + "')}}|{{$.currentTime.strftime('" + tc.layout + "')}}"
			assert.Equal(t, tc.scheduled+"|"+tc.current, formatter.Format(input))
		})
	}
}
