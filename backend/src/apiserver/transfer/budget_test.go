// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package transfer

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExportBudgetChargesEscapedJSONCumulatively(t *testing.T) {
	budget := NewExportBudget(10)
	require.NoError(t, budget.Add("\n")) // JSON quotes, escape, separator = 5 bytes.
	require.NoError(t, budget.Add("\n"))
	require.ErrorContains(t, budget.Add(""), "transfer byte limit")
	require.ErrorContains(t, budget.Reserve(-1), "transfer byte limit")
}

func TestExportBudgetMatchesArchiveEncoding(t *testing.T) {
	for _, row := range []any{
		nil, "<tags> & \n\u2028", json.Number("9007199254740993"),
		map[string]any{"metadata": []any{"a", true, nil}},
	} {
		encoded, err := json.Marshal(row)
		require.NoError(t, err)
		budget := NewExportBudget(len(encoded) + 1)
		require.NoError(t, budget.Add(row))
		require.Zero(t, budget.remaining)
		require.ErrorContains(t, NewExportBudget(len(encoded)).Add(row), "transfer byte limit")
	}
	budget := NewExportBudget(100)
	require.Error(t, budget.Add(json.Number("invalid")))
	require.Equal(t, 100, budget.remaining, "a failed encoding must not consume the budget")
}

func BenchmarkExportBudgetAdd(b *testing.B) {
	for _, size := range []int{1024, 64 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("bytes-%d", size), func(b *testing.B) {
			row := &struct{ Description string }{strings.Repeat("x", size)}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				if err := NewExportBudget(MaxArchiveBytes).Add(row); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
