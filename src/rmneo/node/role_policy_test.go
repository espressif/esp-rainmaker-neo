// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("AttachRolePolicies", func() {
	const certArn = "arn:cert"
	var (
		ctx       *rmngctx.RmngContext
		iotClient *mock.IoTClientMock
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = rmngctx.NewRmngContext(utils.NewSystemActor())
		iotClient = awscommon.GetIoTClient().(*mock.IoTClientMock)
	})

	It("names a role's policy after the role", func() {
		Expect(node.RolePolicyName("bridge")).To(Equal("rmng-bridge-policy"))
	})

	It("attaches nothing when no roles are requested", func() {
		Expect(node.AttachRolePolicies(ctx, node.Registration{Services: []string{"s3"}}, certArn)).To(Succeed())
		Expect(iotClient.GetAttachedPolicies(certArn)).To(BeEmpty())
	})

	It("attaches every role's policy, because roles are independent", func() {
		Expect(node.AttachRolePolicies(ctx, node.Registration{Roles: []string{"bridge", "controller"}}, certArn)).To(Succeed())
		Expect(iotClient.GetAttachedPolicies(certArn)).To(ConsistOf("rmng-bridge-policy", "rmng-controller-policy"))
	})

	It("is idempotent, so a re-claim can attach again", func() {
		reg := node.Registration{Roles: []string{"bridge"}}
		Expect(node.AttachRolePolicies(ctx, reg, certArn)).To(Succeed())
		Expect(node.AttachRolePolicies(ctx, reg, certArn)).To(Succeed())
		Expect(iotClient.GetAttachedPolicies(certArn)).To(ConsistOf("rmng-bridge-policy"))
	})

	It("answers a role whose policy does not exist as unavailable", func() {
		iotClient.MissingPolicies = map[string]bool{"rmng-controller-policy": true}
		err := node.AttachRolePolicies(ctx, node.Registration{Roles: []string{"controller"}}, certArn)
		var unavailable *node.RoleUnavailableError
		Expect(errors.As(err, &unavailable)).To(BeTrue())
		Expect(unavailable.Role).To(Equal("controller"))
	})

	It("answers a transport named as a role as unavailable, since no stack creates its policy", func() {
		iotClient.MissingPolicies = map[string]bool{"rmng-fake-policy": true}
		var unavailable *node.RoleUnavailableError
		Expect(errors.As(node.AttachRolePolicies(ctx, node.Registration{Roles: []string{"fake"}}, certArn), &unavailable)).To(BeTrue())
	})

	It("refuses a role that is not a valid name before attaching anything", func() {
		var unavailable *node.RoleUnavailableError
		Expect(errors.As(node.AttachRolePolicies(ctx, node.Registration{Roles: []string{"bridge", "Not/Valid"}}, certArn), &unavailable)).To(BeTrue())
		Expect(iotClient.GetAttachedPolicies(certArn)).To(BeEmpty())
	})
})

var _ = Describe("RegistrationOf", func() {
	It("adds a legacy capabilities list to the stated services and roles", func() {
		Expect(node.RegistrationOf([]string{"s3"}, nil, []string{"kvs", "bridge"})).To(Equal(node.Registration{Services: []string{"s3", "kvs"}, Roles: []string{"bridge"}}))
	})

	It("drops a legacy entry that names no service or role, which never had a meaning", func() {
		Expect(node.RegistrationOf(nil, nil, []string{"s3", "light"})).To(Equal(node.Registration{Services: []string{"s3"}}))
	})

	It("lists an entry stated twice once", func() {
		Expect(node.RegistrationOf(nil, []string{"bridge"}, []string{"bridge"})).To(Equal(node.Registration{Roles: []string{"bridge"}}))
	})
})
