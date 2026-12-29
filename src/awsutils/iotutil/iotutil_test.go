// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package iotutil_test

import (
	"context"
	"os"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iot"
	"github.com/aws/aws-sdk-go-v2/service/iot/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestAwsIot(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "AwsIot Suite")
}

var _ = Describe("BasicIngestTopic", func() {
	It("prefixes the topic with the rule's Basic Ingest path", func() {
		Expect(iotutil.BasicIngestTopic("node_ts_batch_rule", "rainmaker/nodes/n1/ts/g1/batch")).To(Equal("$aws/rules/node_ts_batch_rule/rainmaker/nodes/n1/ts/g1/batch"))
	})
})

var _ = Describe("AttachDefaultPolicy", func() {
	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
		certArn string
	)

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
		certArn = "arn:aws:iot:us-east-1:123456789012:cert/test-cert-id"

		GinkgoT().Setenv("AWS_REGION", "us-east-1")
		GinkgoT().Setenv("DEFAULT_THING_POLICY_NAME", "rmng-base-node-policy")
		GinkgoT().Setenv("DEVICE_FILE_POLICY_NAME", "rmng-node-file-policy")
	})

	It("should attach only DefaultThingPolicy when capabilities is nil", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, nil)
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf("rmng-base-node-policy"))
	})

	It("should attach only DefaultThingPolicy when capabilities is empty", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf("rmng-base-node-policy"))
	})

	It("should attach DefaultThingPolicy and DeviceFilePolicy when capabilities contains s3", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"s3"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf(
			"rmng-base-node-policy",
			"rmng-node-file-policy",
		))
	})

	It("should not attach DeviceFilePolicy when capabilities does not contain s3", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"other"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf("rmng-base-node-policy"))
	})

	It("should use fallback policy names when env vars are not set", func() {
		os.Unsetenv("DEFAULT_THING_POLICY_NAME")
		os.Unsetenv("DEVICE_FILE_POLICY_NAME")
		GinkgoT().Setenv("RMNG_REGION", "us-east-1")

		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"s3"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf(
			"rmng-base-node-policy",
			"rmng-node-file-policy",
		))
	})
})

var _ = Describe("AttachDefaultPolicy - KVS capability", func() {
	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
		certArn string
	)

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
		certArn = "arn:aws:iot:us-east-1:123456789012:cert/test-cert-kvs"

		GinkgoT().Setenv("AWS_REGION", "us-east-1")
		GinkgoT().Setenv("DEFAULT_THING_POLICY_NAME", "rmng-base-node-policy")
		GinkgoT().Setenv("DEVICE_FILE_POLICY_NAME", "rmng-node-file-policy")
		GinkgoT().Setenv("DEVICE_VIDEO_POLICY_NAME", "rmng-node-video-policy")
	})

	It("should attach DefaultThingPolicy and DeviceVideoPolicy when capabilities contains kvs", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"kvs"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf(
			"rmng-base-node-policy",
			"rmng-node-video-policy",
		))
	})

	It("should attach all three policies when capabilities contains both s3 and kvs", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"s3", "kvs"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf(
			"rmng-base-node-policy",
			"rmng-node-file-policy",
			"rmng-node-video-policy",
		))
	})

	It("should not attach DeviceVideoPolicy when capabilities does not contain kvs", func() {
		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"s3"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf(
			"rmng-base-node-policy",
			"rmng-node-file-policy",
		))
	})

	It("should use fallback DeviceVideoPolicy name when env var is not set", func() {
		os.Unsetenv("DEVICE_VIDEO_POLICY_NAME")
		GinkgoT().Setenv("RMNG_REGION", "us-east-1")

		err := iotutil.AttachDefaultPolicy(ctx, certArn, []string{"kvs"})
		Expect(err).To(BeNil())

		Expect(iotMock.GetAttachedPolicies(certArn)).To(ConsistOf(
			"rmng-base-node-policy",
			"rmng-node-video-policy",
		))
	})
})

var _ = Describe("CreateSignalingChannel", func() {
	var (
		ctx     context.Context
		kvsMock *mock.KVSClientMock
	)

	BeforeEach(func() {
		ctx = context.Background()
		kvsMock = mock.NewKVSClientMock()
		awscommon.SetKVSClient(kvsMock)
	})

	It("should create a signaling channel successfully", func() {
		err := iotutil.CreateSignalingChannel(ctx, "rmng-v1-test-node")
		Expect(err).To(BeNil())

		channel, exists := kvsMock.GetChannelDirect("rmng-v1-test-node")
		Expect(exists).To(BeTrue())
		Expect(channel.ChannelName).To(Equal("rmng-v1-test-node"))
	})

	It("should return nil when channel already exists (idempotent)", func() {
		// Create channel first time
		err := iotutil.CreateSignalingChannel(ctx, "rmng-v1-test-node")
		Expect(err).To(BeNil())

		// Create same channel again — should not error
		err = iotutil.CreateSignalingChannel(ctx, "rmng-v1-test-node")
		Expect(err).To(BeNil())
	})

	It("should return error when KVS service fails", func() {
		kvsMock.ForceCreateError = true

		err := iotutil.CreateSignalingChannel(ctx, "rmng-v1-test-node")
		Expect(err).ToNot(BeNil())
		Expect(err.Error()).To(ContainSubstring("failed to create signaling channel"))
	})
})

var _ = Describe("EnsureSignalingChannel", func() {
	var (
		ctx     context.Context
		kvsMock *mock.KVSClientMock
	)

	BeforeEach(func() {
		ctx = context.Background()
		kvsMock = mock.NewKVSClientMock()
		awscommon.SetKVSClient(kvsMock)
	})

	It("creates rmng-v1-{node_id} for a kvs node", func() {
		Expect(iotutil.EnsureSignalingChannel(ctx, "node-1", []string{"s3", "kvs"})).To(Succeed())
		_, exists := kvsMock.GetChannelDirect("rmng-v1-node-1")
		Expect(exists).To(BeTrue())
	})

	It("does nothing for a node without the kvs capability", func() {
		Expect(iotutil.EnsureSignalingChannel(ctx, "node-1", []string{"s3"})).To(Succeed())
		Expect(iotutil.EnsureSignalingChannel(ctx, "node-1", nil)).To(Succeed())
		Expect(kvsMock.Channels).To(BeEmpty())
	})

	It("propagates a KVS failure", func() {
		kvsMock.ForceCreateError = true
		Expect(iotutil.EnsureSignalingChannel(ctx, "node-1", []string{"kvs"})).NotTo(Succeed())
	})
})

var _ = Describe("ListAttachedPolicies and AttachPolicies", func() {
	const (
		srcArn = "arn:aws:iot:us-east-1:123456789012:cert/src-cert"
		dstArn = "arn:aws:iot:us-east-1:123456789012:cert/dst-cert"
	)
	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
	)

	attach := func(target string, names ...string) {
		for _, name := range names {
			_, err := iotMock.AttachPolicy(ctx, &iot.AttachPolicyInput{PolicyName: aws.String(name), Target: aws.String(target)})
			Expect(err).To(BeNil())
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
	})

	It("lists every policy attached to a principal", func() {
		attach(srcArn, "rmng-base-node-policy", "rmng-node-file-policy")

		names, err := iotutil.ListAttachedPolicies(ctx, srcArn)
		Expect(err).To(BeNil())
		Expect(names).To(ConsistOf("rmng-base-node-policy", "rmng-node-file-policy"))
	})

	It("reads every page when the policies span several", func() {
		iotMock.PolicyPageSize = 2
		attach(srcArn, "p1", "p2", "p3", "p4", "p5")

		names, err := iotutil.ListAttachedPolicies(ctx, srcArn)
		Expect(err).To(BeNil())
		Expect(names).To(ConsistOf("p1", "p2", "p3", "p4", "p5"))
	})

	It("lists nothing for a principal with no policies", func() {
		names, err := iotutil.ListAttachedPolicies(ctx, srcArn)
		Expect(err).To(BeNil())
		Expect(names).To(BeEmpty())
	})

	It("fails when the policies cannot be listed", func() {
		iotMock.ForceListAttachedPoliciesError = true

		_, err := iotutil.ListAttachedPolicies(ctx, srcArn)
		Expect(err).To(HaveOccurred())
	})

	It("attaches each policy once, including ones repeated or already attached", func() {
		attach(dstArn, "rmng-base-node-policy")

		Expect(iotutil.AttachPolicies(ctx, dstArn, []string{"rmng-bridge-policy", "rmng-base-node-policy", "rmng-node-file-policy", "rmng-bridge-policy"})).To(Succeed())

		Expect(iotMock.GetAttachedPolicies(dstArn)).To(ConsistOf("rmng-base-node-policy", "rmng-node-file-policy", "rmng-bridge-policy"))
	})

	It("fails when a policy cannot be attached", func() {
		iotMock.ForcePolicyAttachmentError = true

		Expect(iotutil.AttachPolicies(ctx, dstArn, []string{"rmng-base-node-policy"})).NotTo(Succeed())
	})
})

var _ = Describe("DescribeCertificate", func() {
	const certPEM = "-----BEGIN CERTIFICATE-----\nnot parsed by the mock\n-----END CERTIFICATE-----\n"
	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
	)

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
		iotMock.Certificates["cert-1"] = mock.Certificate{Arn: "arn:aws:iot:us-east-1:123456789012:cert/cert-1", Status: types.CertificateStatusInactive, Cert: certPEM}
	})

	It("describes a certificate by id, whatever its status", func() {
		desc, err := iotutil.DescribeCertificate(ctx, "cert-1")
		Expect(err).To(BeNil())
		Expect(aws.ToString(desc.CertificateArn)).To(Equal("arn:aws:iot:us-east-1:123456789012:cert/cert-1"))
		Expect(desc.Status).To(Equal(types.CertificateStatusInactive))
		Expect(aws.ToString(desc.CertificatePem)).To(Equal(certPEM))
	})

	It("returns nil for an id AWS does not have", func() {
		desc, err := iotutil.DescribeCertificate(ctx, "cert-2")
		Expect(err).To(BeNil())
		Expect(desc).To(BeNil())

		_, err = iotutil.DescribeCertificateARN(ctx, "cert-2")
		Expect(err).To(HaveOccurred())
	})

	It("fails on any other error", func() {
		iotMock.ForceDescribeCertificateError = true

		_, err := iotutil.DescribeCertificate(ctx, "cert-1")
		Expect(err).To(HaveOccurred())
		_, err = iotutil.DescribeCertificateARN(ctx, "cert-1")
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("DeactivateAttachedCertsExcept", func() {
	const thing = "node-retire-1"
	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
	)

	attach := func(certID string, status types.CertificateStatus) {
		arn := "arn:aws:iot:us-east-1:123456789012:cert/" + certID
		iotMock.Certificates[certID] = mock.Certificate{Arn: arn, Status: status}
		Expect(iotutil.AttachCertificateToThing(ctx, thing, arn)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
		Expect(iotutil.CreateThing(ctx, thing)).To(Succeed())
	})

	It("deactivates and detaches every certificate on the thing, an inactive one included", func() {
		attach("cert-a", types.CertificateStatusActive)
		attach("cert-b", types.CertificateStatusInactive)

		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).To(Succeed())
		Expect(iotMock.Things[thing].CertificateIds).To(BeEmpty())
		Expect(iotMock.Certificates["cert-a"].Status).To(Equal(types.CertificateStatusInactive))
		Expect(iotMock.Certificates["cert-b"].Status).To(Equal(types.CertificateStatusInactive))
	})

	It("reads every page of the thing's principals", func() {
		iotMock.PrincipalPageSize = 1
		attach("cert-a", types.CertificateStatusActive)
		attach("cert-b", types.CertificateStatusActive)
		attach("cert-c", types.CertificateStatusActive)

		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).To(Succeed())
		Expect(iotMock.Things[thing].CertificateIds).To(BeEmpty())
		for _, id := range []string{"cert-a", "cert-b", "cert-c"} {
			Expect(iotMock.Certificates[id].Status).To(Equal(types.CertificateStatusInactive), id)
		}
	})

	It("keeps the certificate it is told to keep", func() {
		attach("cert-a", types.CertificateStatusActive)
		attach("cert-b", types.CertificateStatusActive)

		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "cert-b")).To(Succeed())
		Expect(iotMock.Things[thing].CertificateIds).To(ConsistOf("cert-b"))
		Expect(iotMock.Certificates["cert-a"].Status).To(Equal(types.CertificateStatusInactive))
		Expect(iotMock.Certificates["cert-b"].Status).To(Equal(types.CertificateStatusActive))
	})

	It("does nothing for a thing with no certificate, or no thing", func() {
		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).To(Succeed())
		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, "no-such-thing", "")).To(Succeed())
	})

	It("detaches nothing when a certificate cannot be deactivated", func() {
		attach("cert-a", types.CertificateStatusActive)
		iotMock.ForceUpdateCertificateError = true

		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).NotTo(Succeed())
		Expect(iotMock.Things[thing].CertificateIds).To(ConsistOf("cert-a"))
		Expect(iotMock.Certificates["cert-a"].Status).To(Equal(types.CertificateStatusActive))
	})

	It("fails when the principals cannot be listed", func() {
		attach("cert-a", types.CertificateStatusActive)
		iotMock.ForceListPrincipalsError = true

		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).NotTo(Succeed())
		Expect(iotMock.Certificates["cert-a"].Status).To(Equal(types.CertificateStatusActive))
	})

	It("retires only a snapshot, sparing a certificate attached after it", func() {
		attach("cert-a", types.CertificateStatusActive)
		snapshot, err := iotutil.GetThingCertificateArns(ctx, thing)
		Expect(err).To(BeNil())
		Expect(snapshot).To(ConsistOf("arn:aws:iot:us-east-1:123456789012:cert/cert-a"))
		attach("cert-b", types.CertificateStatusActive)
		attach("cert-c", types.CertificateStatusActive)

		Expect(iotutil.DeactivateListedCertsExcept(ctx, thing, snapshot, "cert-c")).To(Succeed())
		Expect(iotMock.Things[thing].CertificateIds).To(ConsistOf("cert-b", "cert-c"))
		Expect(iotMock.Certificates["cert-a"].Status).To(Equal(types.CertificateStatusInactive))
		Expect(iotMock.Certificates["cert-b"].Status).To(Equal(types.CertificateStatusActive))
	})

	It("lists nothing for a missing thing and fails when the principals cannot be listed", func() {
		Expect(iotutil.GetThingCertificateArns(ctx, "no-such-thing")).To(BeEmpty())
		iotMock.ForceListPrincipalsError = true
		_, err := iotutil.GetThingCertificateArns(ctx, thing)
		Expect(err).To(HaveOccurred())
	})

	It("fails when a certificate cannot be detached, leaving it inactive for a retry to detach", func() {
		attach("cert-a", types.CertificateStatusActive)
		iotMock.ForceDetachPrincipalError = true

		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).NotTo(Succeed())
		Expect(iotMock.Certificates["cert-a"].Status).To(Equal(types.CertificateStatusInactive))

		iotMock.ForceDetachPrincipalError = false
		Expect(iotutil.DeactivateAttachedCertsExcept(ctx, thing, "")).To(Succeed())
		Expect(iotMock.Things[thing].CertificateIds).To(BeEmpty())
	})
})

var _ = Describe("GetThingForCertificate", func() {
	const certID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	certArn := "arn:aws:iot:us-east-1:123456789012:cert/" + certID

	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
	)

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
	})

	It("returns the thing the certificate is attached to", func() {
		iotMock.AttachTestCertificate("node-1", certID)
		Expect(iotutil.GetThingForCertificate(ctx, certArn)).To(Equal("node-1"))
	})

	It("fails for a certificate attached to no thing", func() {
		_, err := iotutil.GetThingForCertificate(ctx, certArn)
		Expect(err).To(HaveOccurred())
	})

	It("fails for a certificate attached to more than one thing", func() {
		iotMock.AttachTestCertificate("node-1", certID)
		iotMock.AttachTestCertificate("node-2", certID)
		_, err := iotutil.GetThingForCertificate(ctx, certArn)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("EnsureCertificate", func() {
	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
		certPEM string
	)

	BeforeEach(func() {
		ctx = context.Background()
		iotMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotMock)
		certPEM = test_utils.SelfSignedCertPEM("node-1")
	})

	It("registers a certificate once and finds the same ARN after that", func() {
		arn, created, err := iotutil.EnsureCertificate(ctx, certPEM)
		Expect(err).To(BeNil())
		Expect(created).To(BeTrue())

		again, created, err := iotutil.EnsureCertificate(ctx, certPEM)
		Expect(err).To(BeNil())
		Expect(created).To(BeFalse())
		Expect(again).To(Equal(arn))
	})

	It("fails when AWS cannot register or describe", func() {
		iotMock.ForceCertificateError = true
		_, _, err := iotutil.EnsureCertificate(ctx, certPEM)
		Expect(err).To(HaveOccurred())

		iotMock.ForceCertificateError = false
		_, _, err = iotutil.EnsureCertificate(ctx, certPEM)
		Expect(err).To(BeNil())
		iotMock.ForceDescribeCertificateError = true
		_, _, err = iotutil.EnsureCertificate(ctx, certPEM)
		Expect(err).To(HaveOccurred())
	})
})
