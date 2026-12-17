// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package parallel

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestParallel(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Parallel Suite")
}

var _ = Describe("ProcessParallel", func() {
	double := func(_ context.Context, x int) (int, error) { return x * 2, nil }

	It("returns results in input order", func() {
		results, failed, last, err := ProcessParallel(context.Background(), []int{1, 2, 3, 4, 5}, double, ParallelOptions{MaxRoutines: 3})
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeEmpty())
		Expect(results).To(Equal([]int{2, 4, 6, 8, 10}))
		Expect(last).To(Equal(5))
	})

	It("keeps input order when later items finish first", func() {
		slowFirst := func(_ context.Context, item int) (int, error) {
			time.Sleep(time.Duration(5-item) * 5 * time.Millisecond)
			return item, nil
		}
		results, _, _, err := ProcessParallel(context.Background(), []int{1, 2, 3, 4}, slowFirst, ParallelOptions{MaxRoutines: 4})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(Equal([]int{1, 2, 3, 4}))
	})

	It("runs with a nil ctx", func() {
		//nolint:staticcheck // SA1012: nil ctx is the case under test
		results, failed, _, err := ProcessParallel(nil, []int{1, 2}, double)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed).To(BeEmpty())
		Expect(results).To(Equal([]int{2, 4}))
	})

	It("returns nothing for no items", func() {
		results, failed, last, err := ProcessParallel(context.Background(), []int{}, double)
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(BeNil())
		Expect(failed).To(BeNil())
		Expect(last).To(BeZero())
	})

	It("runs every item and returns the ones that failed, their errors joined", func() {
		var ran atomic.Int32
		errTwo, errFour := errors.New("two"), errors.New("four")
		results, failed, _, err := ProcessParallel(context.Background(), []int{1, 2, 3, 4}, func(_ context.Context, item int) (int, error) {
			ran.Add(1)
			switch item {
			case 2:
				return 0, errTwo
			case 4:
				return 0, errFour
			}
			return item, nil
		})
		Expect(ran.Load()).To(Equal(int32(4)))
		Expect(failed).To(Equal([]int{2, 4}))
		Expect(err).To(MatchError(errTwo))
		Expect(err).To(MatchError(errFour))
		Expect(results).To(Equal([]int{1, 0, 3, 0}))
	})

	It("counts a panic as that item's failure", func() {
		results, failed, _, err := ProcessParallel(context.Background(), []string{"ok", "boom"}, func(_ context.Context, item string) (string, error) {
			if item == "boom" {
				panic("bad item")
			}
			return item, nil
		})
		Expect(failed).To(Equal([]string{"boom"}))
		Expect(err).To(MatchError(ContainSubstring("bad item")))
		Expect(results).To(Equal([]string{"ok", ""}))
	})

	It("caps concurrency at MaxRoutines", func() {
		var inFlight, peak atomic.Int32
		_, _, _, err := ProcessParallel(context.Background(), make([]int, 20), func(_ context.Context, item int) (int, error) {
			running := inFlight.Add(1)
			for {
				p := peak.Load()
				if running <= p || peak.CompareAndSwap(p, running) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			return item, nil
		}, ParallelOptions{MaxRoutines: 3})
		Expect(err).NotTo(HaveOccurred())
		Expect(peak.Load()).To(BeNumerically("<=", 3))
	})

	It("starts nothing once ctx has ended and lists every item as failed", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var calls atomic.Int32
		_, failed, _, err := ProcessParallel(ctx, []int{1, 2, 3}, func(_ context.Context, item int) (int, error) {
			calls.Add(1)
			return item, nil
		})
		Expect(err).To(MatchError(context.Canceled))
		Expect(failed).To(Equal([]int{1, 2, 3}))
		Expect(calls.Load()).To(BeZero())
	})

	It("stops once ctx ends mid-run and lists every item that did not run", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		results, failed, last, err := ProcessParallel(ctx, []int{1, 2, 3, 4, 5}, func(_ context.Context, item int) (int, error) {
			if item == 2 {
				cancel()
			}
			return item, nil
		}, ParallelOptions{MaxRoutines: 1})
		Expect(err).To(MatchError(context.Canceled))
		// Items handed over after the cancel are skipped by the worker, so lastProcessed can run ahead of what ran.
		Expect(last).To(BeElementOf(2, 3, 4))
		Expect(failed).To(Equal([]int{3, 4, 5}))
		Expect(results[:2]).To(Equal([]int{1, 2}))
	})

	It("hands fn the caller's ctx", func() {
		type key struct{}
		ctx := context.WithValue(context.Background(), key{}, "v")
		results, _, _, err := ProcessParallel(ctx, []int{1}, func(ctx context.Context, _ int) (string, error) {
			return ctx.Value(key{}).(string), nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(Equal([]string{"v"}))
	})
})
