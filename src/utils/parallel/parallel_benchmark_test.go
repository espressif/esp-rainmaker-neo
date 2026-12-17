// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package parallel

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Baseline, Apple M5, `go test -run '^$' -bench BenchmarkParallelProcessing -benchmem ./src/utils/parallel/`:
// BenchmarkParallelProcessing/100_items-10      21902     54209 ns/op    5402 B/op   29 allocs/op
// BenchmarkParallelProcessing/1000_items-10      2443    493100 ns/op   28245 B/op   29 allocs/op
// BenchmarkParallelProcessing/10000_items-10      244   4884169 ns/op  259413 B/op   36 allocs/op
func BenchmarkParallelProcessing(b *testing.B) {
	for _, itemCount := range []int{100, 1000, 10000} {
		items := make([]int, itemCount)
		for i := range items {
			items[i] = i
		}
		work := func(_ context.Context, item int) (int, error) {
			time.Sleep(time.Microsecond)
			return item * 2, nil
		}
		b.Run(fmt.Sprintf("%d_items", itemCount), func(b *testing.B) {
			for b.Loop() {
				_, _, _, _ = ProcessParallel(context.Background(), items, work, ParallelOptions{MaxRoutines: 10})
			}
		})
	}
}
