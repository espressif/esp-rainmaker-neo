// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package parallel

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

type ParallelOptions struct {
	MaxRoutines uint // default: four per CPU, as the work is I/O bound
}

// ProcessParallel runs fn on every item, whatever happens to the others, until ctx ends: items {1, 2, 3} where 2 fails -> results [r1, zero, r3], failed [2], 2's error. failed also lists an item that panicked or that ctx ended before it ran; lastProcessed is the last item handed to a worker. fn gets ctx, so an in-flight AWS call honours the caller's deadline.
//
// If you change this function, run BenchmarkParallelProcessing to check that performance has not degraded.
func ProcessParallel[T, R any](ctx context.Context, items []T, fn func(context.Context, T) (R, error), opts ...ParallelOptions) (results []R, failed []T, lastProcessed T, err error) {
	if len(items) == 0 {
		return nil, nil, lastProcessed, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var opt ParallelOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	// Each slot is written by the one worker that takes its index, so no lock is needed.
	results = make([]R, len(items))
	errs := make([]error, len(items))
	ran := make([]bool, len(items))
	limit := routineLimit(opt, len(items))

	// Flow: the dispatcher feeds item indices into workChan; limit workers take them and run fn; after wg.Wait, any item that did not run or returned an error goes into failed.
	workChan := make(chan int, limit)
	var wg sync.WaitGroup

	// Workers: a fixed pool, so 10,000 items cost limit goroutines, not 10,000.
	for range limit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range workChan {
				// Checked before running: select picks at random when ctx is done and the buffer has room, so an index can arrive after ctx ended. It is then left unrun and listed in failed.
				if ctx.Err() != nil {
					return
				}
				ran[i] = true
				results[i], errs[i] = run(ctx, fn, items[i], i)
			}
		}()
	}

	// Dispatcher: hands indices over in input order and stops at ctx's deadline. It is part of wg so its writes to lastProcessed happen-before the read at return; it is not a worker, so close(workChan) still runs first.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(workChan)
		for i, item := range items {
			select {
			case <-ctx.Done():
				return
			case workChan <- i:
				lastProcessed = item
			}
		}
	}()

	// Workers exit at their next item once ctx is cancelled; an fn that ignores ctx can still block here.
	wg.Wait()

	// Collect: an item that never ran failed with ctx's error, one that ran failed with its own.
	var failures []error
	for i, item := range items {
		switch {
		case !ran[i]:
			failed = append(failed, item)
		case errs[i] != nil:
			failed = append(failed, item)
			failures = append(failures, errs[i])
		}
	}
	if len(failed) > len(failures) {
		failures = append(failures, ctx.Err())
	}
	return results, failed, lastProcessed, errors.Join(failures...)
}

// run turns a panic in fn into that item's error, so one bad item cannot crash the Lambda or vanish from failed.
func run[T, R any](ctx context.Context, fn func(context.Context, T) (R, error), item T, i int) (result R, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = rmerror.NewRMError(nil, fmt.Sprintf("parallel worker panicked on item %d: %v", i, recovered))
		}
	}()
	return fn(ctx, item)
}

// routineLimit is how many items run at once: MaxRoutines, never more than the items, else four per CPU.
func routineLimit(opt ParallelOptions, items int) int {
	if opt.MaxRoutines > 0 {
		return int(min(opt.MaxRoutines, uint(items))) //nolint:gosec // G115: capped at len(items), so it fits an int
	}
	return min(runtime.NumCPU()*4, items)
}
