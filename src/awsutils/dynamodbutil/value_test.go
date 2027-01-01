// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package dynamodbutil_test

import (
	"encoding/json"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("CheckJSONValue", func() {
	DescribeTable("accepts what DynamoDB can store, and refuses the rest",
		func(text string, storable bool) {
			var value any
			Expect(json.Unmarshal([]byte(text), &value)).To(Succeed())
			if storable {
				Expect(dynamodbutil.CheckJSONValue(value)).To(Succeed())
			} else {
				Expect(dynamodbutil.CheckJSONValue(value)).NotTo(Succeed())
			}
		},
		Entry("every JSON type", `{"text": "", "number": 21.5, "on": true, "none": null, "list": [1, {}], "empty": []}`, true),
		Entry("zero", `0`, true),
		Entry("the largest power of ten", `-1e125`, true),
		Entry("the smallest number", `1e-130`, true),
		Entry("a nested number too large", `{"a": [1e126]}`, false),
		Entry("a number too small", `-1e-131`, false),
		Entry("a nested empty field name", `[{"": 1}]`, false),
	)

	It("refuses a stored type JSON has none for", func() {
		Expect(dynamodbutil.CheckJSONValue([]any{[]byte("x")})).NotTo(Succeed())
	})
})
