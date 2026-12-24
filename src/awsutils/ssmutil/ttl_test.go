// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package ssmutil_test

import (
	"context"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
)

func TestSSMUtil(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "SSMUtil Suite")
}

var _ = Describe("GetParameterTTLCached", func() {
	const (
		param = "/rmng/base/ttl-test"
		ttl   = time.Minute
	)

	var (
		ctx          context.Context
		clock        time.Time
		restoreClock func()
	)

	// store writes to SSM without touching the caches, as another Lambda's write does.
	store := func(value string) {
		Expect(ssmutil.StoreParameterSecure(ctx, param, value)).To(Succeed())
	}
	read := func() string {
		value, err := ssmutil.GetParameterTTLCached(ctx, param, ttl)
		Expect(err).To(BeNil())
		return value
	}
	readEnvCached := func() string {
		value, err := ssmutil.GetParameterEnvCached(ctx, param, false)
		Expect(err).To(BeNil())
		return value
	}

	BeforeEach(func() {
		ctx = context.Background()
		awscommon.SetSSMClient(mock.NewMockSSM())
		Expect(ssmutil.ClearAllCachedParameters()).To(Succeed())
		clock = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		restoreClock = ssmutil.SetNow(func() time.Time { return clock })
	})

	AfterEach(func() {
		restoreClock()
		Expect(ssmutil.ClearAllCachedParameters()).To(Succeed())
	})

	DescribeTable("serves the cached value until the TTL ends",
		func(elapsed time.Duration, want string) {
			store("a")
			Expect(read()).To(Equal("a"))
			store("b")
			clock = clock.Add(elapsed)
			Expect(read()).To(Equal(want))
		},
		Entry("one second before the TTL", ttl-time.Second, "a"),
		Entry("at the TTL", ttl, "b"),
	)

	It("reads SSM again after ClearCachedParameter", func() {
		store("a")
		Expect(read()).To(Equal("a"))
		store("b")
		Expect(ssmutil.ClearCachedParameter(param)).To(Succeed())
		Expect(read()).To(Equal("b"))
	})

	It("clears the TTL cache and the SSM_ env cache with ClearAllCachedParameters", func() {
		store("a")
		Expect(read()).To(Equal("a"))
		Expect(readEnvCached()).To(Equal("a"))
		store("b")
		Expect(ssmutil.ClearAllCachedParameters()).To(Succeed())
		Expect(read()).To(Equal("b"))
		Expect(readEnvCached()).To(Equal("b"))
	})

	It("does not cache an error", func() {
		_, err := ssmutil.GetParameterTTLCached(ctx, param, ttl)
		Expect(err).NotTo(BeNil())
		store("a")
		Expect(read()).To(Equal("a"))
	})

	It("does not change GetParameterEnvCached", func() {
		store("a")
		Expect(read()).To(Equal("a"))
		Expect(readEnvCached()).To(Equal("a"))
		store("b")
		clock = clock.Add(ttl)
		Expect(readEnvCached()).To(Equal("a"), "the SSM_ env cache has no TTL")
	})

	It("is safe for concurrent readers", func() {
		store("a")
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				value, err := ssmutil.GetParameterTTLCached(ctx, param, ttl)
				Expect(err).To(BeNil())
				Expect(value).To(Equal("a"))
			}()
		}
		wg.Wait()
	})
})
