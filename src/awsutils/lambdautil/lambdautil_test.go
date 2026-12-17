// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package lambdautil_test

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
)

func TestLambdaUtil(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "LambdaUtil Suite")
}

var _ = Describe("lambdautil", func() {
	var lambdaMock *mock.LambdaMock

	BeforeEach(func() {
		lambdaMock = mock.NewLambdaMock()
		awscommon.SetLambdaClient(lambdaMock)
	})

	It("returns a missing function's error from an async invoke, so a core caller logs it", func() {
		err := lambdautil.InvokeAsync(context.Background(), "rmng-no-such-function", map[string]string{"k": "v"})
		Expect(err).To(HaveOccurred())
		Expect(lambdautil.IsNotDeployed(err)).To(BeTrue())
	})

	It("does not take another invoke failure for a missing function", func() {
		lambdaMock.InvokeError = errors.New("TooManyRequestsException")
		err := lambdautil.InvokeAsync(context.Background(), "rmng-any-function", nil)
		Expect(err).To(HaveOccurred())
		Expect(lambdautil.IsNotDeployed(err)).To(BeFalse())
		Expect(lambdautil.IsNotDeployed(nil)).To(BeFalse())
	})

	It("finds a deployed function by a DryRun that runs nothing", func() {
		ran := false
		mock.LambdaHandlerMap["rmng-deployed-function"] = func(context.Context, []byte) ([]byte, error) { ran = true; return nil, nil }
		DeferCleanup(func() { delete(mock.LambdaHandlerMap, "rmng-deployed-function") })
		Expect(lambdautil.IsDeployed(context.Background(), "rmng-deployed-function")).To(BeTrue())
		Expect(ran).To(BeFalse())
	})

	It("reports a missing function as not deployed, and any other failure as an error", func() {
		Expect(lambdautil.IsDeployed(context.Background(), "rmng-no-such-function")).To(BeFalse())
		lambdaMock.InvokeError = errors.New("TooManyRequestsException")
		_, err := lambdautil.IsDeployed(context.Background(), "rmng-any-function")
		Expect(err).To(HaveOccurred())
	})
})
