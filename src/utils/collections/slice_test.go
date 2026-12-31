// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package collections_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
)

func TestCollections(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Collections Suite")
}

var _ = Describe("Unique", func() {
	DescribeTable("keeps the first of each value, in the original order",
		func(items, want []string) {
			Expect(collections.Unique(items)).To(Equal(want))
		},
		Entry("repeats that are not next to each other", []string{"b", "a", "b", "a"}, []string{"b", "a"}),
		Entry("no repeats", []string{"b", "a"}, []string{"b", "a"}),
		Entry("nil", nil, nil),
	)

	It("leaves the input unchanged", func() {
		items := []int{2, 1, 2}
		Expect(collections.Unique(items)).To(Equal([]int{2, 1}))
		Expect(items).To(Equal([]int{2, 1, 2}))
	})
})

var _ = Describe("Union", func() {
	DescribeTable("is the entries of every list in order, each once",
		func(want []string, lists ...[]string) {
			Expect(collections.Union(lists...)).To(Equal(want))
		},
		Entry("lists that overlap", []string{"a", "b", "c"}, []string{"a", "b"}, []string{"b", "c"}),
		Entry("a nil list", []string{"a"}, nil, []string{"a", "a"}),
		Entry("no lists", nil),
	)
})
