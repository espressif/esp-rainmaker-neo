// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mfg_test

import (
	"crypto/ecdh"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless"
	iotwirelesstypes "github.com/aws/aws-sdk-go-v2/service/iotwireless/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/mfg"
)

// testdata: v1-v3 inputs and mfg.bin are from Amazon's sid_provision (espressif/esp32c6); v4 is v1 relabelled with a real P-256 device key (d*G of its own private key), packed by the same tool. Every value is synthetic.

func TestSidewalkMfg(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Sidewalk MFG Suite")
}

// sharedV4 holds v4's inputs, which the IoT Wireless mock serves too.
const sharedV4 = "../../test/mock/testdata/sidewalk/v4"

func readFixture(vector, name string) []byte {
	dir := filepath.Join("testdata", vector)
	if vector == "v4" && strings.HasPrefix(name, "get_") {
		dir = sharedV4
	}
	content, err := os.ReadFile(filepath.Join(dir, name))
	ExpectWithOffset(2, err).NotTo(HaveOccurred())
	return content
}

func load(vector string) (*iotwireless.GetWirelessDeviceOutput, *iotwireless.GetDeviceProfileOutput) {
	var device iotwireless.GetWirelessDeviceOutput
	var profile iotwireless.GetDeviceProfileOutput
	ExpectWithOffset(1, json.Unmarshal(readFixture(vector, "get_wireless_device.json"), &device)).To(Succeed())
	ExpectWithOffset(1, json.Unmarshal(readFixture(vector, "get_device_profile.json"), &profile)).To(Succeed())
	return &device, &profile
}

func entry(list []iotwirelesstypes.CertificateList, alg iotwirelesstypes.SigningAlg) *iotwirelesstypes.CertificateList {
	for i := range list {
		if list[i].SigningAlg == alg {
			return &list[i]
		}
	}
	Fail("no entry for " + string(alg))
	return nil
}

func without(list []iotwirelesstypes.CertificateList, alg iotwirelesstypes.SigningAlg) []iotwirelesstypes.CertificateList {
	var out []iotwirelesstypes.CertificateList
	for _, certificate := range list {
		if certificate.SigningAlg != alg {
			out = append(out, certificate)
		}
	}
	return out
}

func editChain(device *iotwireless.GetWirelessDeviceOutput, alg iotwirelesstypes.SigningAlg, edit func([]byte) []byte) {
	certificate := entry(device.Sidewalk.DeviceCertificates, alg)
	raw, err := base64.StdEncoding.DecodeString(*certificate.Value)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	certificate.Value = aws.String(base64.StdEncoding.EncodeToString(edit(raw)))
}

var _ = Describe("Pack", func() {
	DescribeTable("should match sid_provision byte for byte",
		func(vector string) {
			device, profile := load(vector)
			got, err := mfg.Pack(device, profile)
			Expect(err).NotTo(HaveOccurred())
			Expect(hex.EncodeToString(got)).To(Equal(hex.EncodeToString(readFixture(vector, "mfg.bin"))))
		},
		Entry("baseline, 4-byte serials", "v1"),
		Entry("long DeviceTypeId, DAK ApId ignored, 33-byte P-256 scalar, uppercase hex", "v2"),
		Entry("long-form serials", "v3"),
		Entry("real P-256 device key", "v4"),
	)

	It("should refuse a profile whose DAK carries ApId but no DeviceTypeId, as sid_provision does", func() {
		device, profile := load("n1_dak_apid_only")
		_, err := mfg.Pack(device, profile)
		Expect(err).To(MatchError(mfg.ErrMissingDeviceTypeID))
	})

	It("should take the first DAK entry that carries a DeviceTypeId", func() {
		device, profile := load("v1")
		want, err := mfg.Pack(device, profile)
		Expect(err).NotTo(HaveOccurred())
		dak := profile.Sidewalk.DakCertificateMetadata
		profile.Sidewalk.DakCertificateMetadata = append([]iotwirelesstypes.DakCertificateMetadata{{ApId: aws.String("ZZ99")}}, dak...)
		Expect(mfg.Pack(device, profile)).To(Equal(want))
	})

	It("should take the first of two DAK entries that both carry a DeviceTypeId", func() {
		device, profile := load("v1")
		profile.Sidewalk.DakCertificateMetadata = []iotwirelesstypes.DakCertificateMetadata{
			{DeviceTypeId: aws.String("aaaaAB12")},
			{DeviceTypeId: aws.String("zzzzZZ99")},
		}
		got, err := mfg.Pack(device, profile)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[len(got)-4:]).To(Equal([]byte("AB12")))
	})

	It("should take the first P256r1 certificate entry, as sid_provision does", func() {
		device, profile := load("v1")
		raw, err := base64.StdEncoding.DecodeString(*entry(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgP256r1).Value)
		Expect(err).NotTo(HaveOccurred())
		// Same SMSN, different device public key: a valid chain, so only the order decides.
		raw[32] ^= 0xFF
		device.Sidewalk.DeviceCertificates = append(device.Sidewalk.DeviceCertificates, iotwirelesstypes.CertificateList{
			SigningAlg: iotwirelesstypes.SigningAlgP256r1,
			Value:      aws.String(base64.StdEncoding.EncodeToString(raw)),
		})
		got, err := mfg.Pack(device, profile)
		Expect(err).NotTo(HaveOccurred())
		Expect(hex.EncodeToString(got)).To(Equal(hex.EncodeToString(readFixture("v1", "mfg.bin"))))
	})

	It("should keep the APID's case", func() {
		device, profile := load("v1")
		profile.Sidewalk.DakCertificateMetadata[0].DeviceTypeId = aws.String("AB12")
		got, err := mfg.Pack(device, profile)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[len(got)-4:]).To(Equal([]byte("AB12")))
	})

	DescribeTable("should refuse a malformed response",
		func(edit func(*iotwireless.GetWirelessDeviceOutput, *iotwireless.GetDeviceProfileOutput), want error) {
			device, profile := load("v1")
			edit(device, profile)
			got, err := mfg.Pack(device, profile)
			Expect(err).To(MatchError(want))
			Expect(got).To(BeNil())
		},
		Entry("no Sidewalk block on the device", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk = nil
		}, mfg.ErrMissingSidewalk),
		Entry("no Sidewalk block on the profile", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk = nil
		}, mfg.ErrMissingSidewalk),
		Entry("missing SMSN", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.SidewalkManufacturingSn = nil
		}, mfg.ErrInvalidSMSN),
		Entry("short SMSN", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.SidewalkManufacturingSn = aws.String((*device.Sidewalk.SidewalkManufacturingSn)[:62])
		}, mfg.ErrInvalidSMSN),
		Entry("SMSN not hex", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.SidewalkManufacturingSn = aws.String("SMSN-" + strings.Repeat("0", 59))
		}, mfg.ErrInvalidSMSN),
		Entry("application server key 31 bytes", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.ApplicationServerPublicKey = aws.String(strings.Repeat("ab", 31))
		}, mfg.ErrInvalidAppServerKey),
		Entry("application server key 33 bytes", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.ApplicationServerPublicKey = aws.String(strings.Repeat("ab", 33))
		}, mfg.ErrInvalidAppServerKey),
		Entry("missing application server key", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.ApplicationServerPublicKey = nil
		}, mfg.ErrInvalidAppServerKey),
		Entry("P256r1 chain embeds another SMSN", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			editChain(device, iotwirelesstypes.SigningAlgP256r1, func(chain []byte) []byte { chain[0] ^= 0xFF; return chain })
		}, mfg.ErrSMSNMismatch),
		Entry("Ed25519 chain embeds another SMSN", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			editChain(device, iotwirelesstypes.SigningAlgEd25519, func(chain []byte) []byte { chain[31] ^= 0xFF; return chain })
		}, mfg.ErrSMSNMismatch),
		Entry("SMSN differs from both chains", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.SidewalkManufacturingSn = aws.String(strings.Repeat("0f", 32))
		}, mfg.ErrSMSNMismatch),
		Entry("missing P256r1 certificate", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.DeviceCertificates = without(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgP256r1)
		}, mfg.ErrMissingCertificate),
		Entry("missing Ed25519 certificate", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.DeviceCertificates = without(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgEd25519)
		}, mfg.ErrMissingCertificate),
		Entry("certificate entry with no value", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			entry(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgP256r1).Value = nil
		}, mfg.ErrMissingCertificate),
		Entry("missing P256r1 private key", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.PrivateKeys = without(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgP256r1)
		}, mfg.ErrMissingPrivateKey),
		Entry("missing Ed25519 private key", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			device.Sidewalk.PrivateKeys = without(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgEd25519)
		}, mfg.ErrMissingPrivateKey),
		Entry("P256r1 private key 31 bytes", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			entry(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgP256r1).Value = aws.String(strings.Repeat("ab", 31))
		}, mfg.ErrInvalidPrivateKey),
		Entry("P256r1 private key 33 bytes without a leading zero", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			entry(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgP256r1).Value = aws.String(strings.Repeat("ab", 33))
		}, mfg.ErrInvalidPrivateKey),
		Entry("Ed25519 private key with a leading zero, which sid_provision does not strip", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			key := entry(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgEd25519)
			key.Value = aws.String("00" + *key.Value)
		}, mfg.ErrInvalidPrivateKey),
		Entry("private key not hex", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			entry(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgEd25519).Value = aws.String(strings.Repeat("zz", 32))
		}, mfg.ErrInvalidPrivateKey),
		Entry("no DeviceTypeId", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.DakCertificateMetadata[0].DeviceTypeId = nil
		}, mfg.ErrMissingDeviceTypeID),
		Entry("no DAK metadata", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.DakCertificateMetadata = nil
		}, mfg.ErrMissingDeviceTypeID),
		Entry("DeviceTypeId shorter than 4 characters", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.DakCertificateMetadata[0].DeviceTypeId = aws.String("ab1")
		}, mfg.ErrInvalidAPID),
		Entry("APID not ASCII", func(_ *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.DakCertificateMetadata[0].DeviceTypeId = aws.String("type-abé")
		}, mfg.ErrInvalidAPID),
		Entry("truncated P256r1 chain", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			editChain(device, iotwirelesstypes.SigningAlgP256r1, func(chain []byte) []byte { return chain[:len(chain)-1] })
		}, mfg.ErrInvalidChain),
		Entry("chain cut inside a serial", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			editChain(device, iotwirelesstypes.SigningAlgEd25519, func(chain []byte) []byte { return chain[:130] })
		}, mfg.ErrInvalidChain),
		Entry("bytes after the root certificate", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			editChain(device, iotwirelesstypes.SigningAlgEd25519, func(chain []byte) []byte { return append(chain, 0) })
		}, mfg.ErrInvalidChain),
		Entry("chain not base64", func(device *iotwireless.GetWirelessDeviceOutput, _ *iotwireless.GetDeviceProfileOutput) {
			entry(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgP256r1).Value = aws.String("not base64!")
		}, mfg.ErrInvalidChain),
	)
})

var _ = Describe("CheckProfile", func() {
	It("should accept a profile Pack packs", func() {
		_, profile := load("v1")
		Expect(mfg.CheckProfile(profile)).To(Succeed())
	})

	DescribeTable("should refuse a profile Pack refuses",
		func(edit func(*iotwireless.GetDeviceProfileOutput), want error) {
			_, profile := load("v1")
			edit(profile)
			Expect(mfg.CheckProfile(profile)).To(MatchError(want))
		},
		Entry("no Sidewalk block", func(profile *iotwireless.GetDeviceProfileOutput) { profile.Sidewalk = nil }, mfg.ErrMissingSidewalk),
		Entry("application server key 31 bytes", func(profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.ApplicationServerPublicKey = aws.String(strings.Repeat("ab", 31))
		}, mfg.ErrInvalidAppServerKey),
		Entry("no DeviceTypeId", func(profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.DakCertificateMetadata[0].DeviceTypeId = nil
		}, mfg.ErrMissingDeviceTypeID),
		Entry("APID not ASCII", func(profile *iotwireless.GetDeviceProfileOutput) {
			profile.Sidewalk.DakCertificateMetadata[0].DeviceTypeId = aws.String("type-abé")
		}, mfg.ErrInvalidAPID),
	)

	It("should refuse a nil profile", func() {
		Expect(mfg.CheckProfile(nil)).To(MatchError(mfg.ErrMissingSidewalk))
	})

	It("should carry the detail in the message", func() {
		_, profile := load("v1")
		profile.Sidewalk.ApplicationServerPublicKey = aws.String(strings.Repeat("ab", 31))
		err := mfg.CheckProfile(profile)
		Expect(err).To(MatchError(mfg.ErrInvalidAppServerKey))
		Expect(err.Error()).To(ContainSubstring("31 bytes"))
	})
})

var _ = Describe("DevicePublicKey", func() {
	It("should return the public key of the vector's own P-256 private key", func() {
		device, _ := load("v4")
		pub, err := mfg.DevicePublicKey(device)
		Expect(err).NotTo(HaveOccurred())

		der, err := x509.MarshalPKIXPublicKey(pub)
		Expect(err).NotTo(HaveOccurred())
		want, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(readFixture("v4", "device_public_key.b64"))))
		Expect(err).NotTo(HaveOccurred())
		Expect(der).To(Equal(want))

		scalar, err := hex.DecodeString(*entry(device.Sidewalk.PrivateKeys, iotwirelesstypes.SigningAlgP256r1).Value)
		Expect(err).NotTo(HaveOccurred())
		priv, err := ecdh.P256().NewPrivateKey(scalar)
		Expect(err).NotTo(HaveOccurred())
		ecdhPub, err := pub.ECDH()
		Expect(err).NotTo(HaveOccurred())
		Expect(ecdhPub.Equal(priv.PublicKey())).To(BeTrue())
	})

	It("should not need the Ed25519 certificate", func() {
		device, _ := load("v4")
		device.Sidewalk.DeviceCertificates = without(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgEd25519)
		Expect(mfg.DevicePublicKey(device)).NotTo(BeNil())
	})

	DescribeTable("should refuse a key that is not a curve point",
		func(vector string) {
			device, _ := load(vector)
			_, err := mfg.DevicePublicKey(device)
			Expect(err).To(MatchError(mfg.ErrInvalidPublicKey))
		},
		Entry("v1 label bytes", "v1"),
		Entry("v2 label bytes", "v2"),
		Entry("v3 label bytes", "v3"),
	)

	DescribeTable("should refuse a malformed device",
		func(edit func(*iotwireless.GetWirelessDeviceOutput), want error) {
			device, _ := load("v4")
			edit(device)
			pub, err := mfg.DevicePublicKey(device)
			Expect(err).To(MatchError(want))
			Expect(pub).To(BeNil())
		},
		Entry("no Sidewalk block", func(device *iotwireless.GetWirelessDeviceOutput) { device.Sidewalk = nil }, mfg.ErrMissingSidewalk),
		Entry("missing SMSN", func(device *iotwireless.GetWirelessDeviceOutput) { device.Sidewalk.SidewalkManufacturingSn = nil }, mfg.ErrInvalidSMSN),
		Entry("short SMSN", func(device *iotwireless.GetWirelessDeviceOutput) {
			device.Sidewalk.SidewalkManufacturingSn = aws.String(strings.Repeat("ab", 31))
		}, mfg.ErrInvalidSMSN),
		Entry("missing P256r1 certificate", func(device *iotwireless.GetWirelessDeviceOutput) {
			device.Sidewalk.DeviceCertificates = without(device.Sidewalk.DeviceCertificates, iotwirelesstypes.SigningAlgP256r1)
		}, mfg.ErrMissingCertificate),
		Entry("chain embeds another SMSN", func(device *iotwireless.GetWirelessDeviceOutput) {
			editChain(device, iotwirelesstypes.SigningAlgP256r1, func(chain []byte) []byte { chain[0] ^= 0xFF; return chain })
		}, mfg.ErrSMSNMismatch),
		Entry("truncated chain", func(device *iotwireless.GetWirelessDeviceOutput) {
			editChain(device, iotwirelesstypes.SigningAlgP256r1, func(chain []byte) []byte { return chain[:96] })
		}, mfg.ErrInvalidChain),
	)

	It("should refuse a nil device", func() {
		_, err := mfg.DevicePublicKey(nil)
		Expect(err).To(MatchError(mfg.ErrMissingSidewalk))
	})
})
