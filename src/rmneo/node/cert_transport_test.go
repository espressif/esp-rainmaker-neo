// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"

	"github.com/aws/aws-sdk-go-v2/aws"
	iottypes "github.com/aws/aws-sdk-go-v2/service/iot/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// keyAndCert self-signs a certificate whose subject carries extra after the CN, and parses it back as a verifier would.
func keyAndCert(extra ...pkix.AttributeTypeAndValue) (*x509.Certificate, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "node-1", ExtraNames: extra},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return cert, key
}

func rsaKey(bits int) *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, bits)
	Expect(err).NotTo(HaveOccurred())
	return key
}

// certPEMForKey self-signs a node-1 certificate over any signer's key, for the key types keyAndCert does not make.
func certPEMForKey(key crypto.Signer) string {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "node-1"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func certWithNames(extra ...pkix.AttributeTypeAndValue) *x509.Certificate {
	cert, _ := keyAndCert(extra...)
	return cert
}

func describe(cert *x509.Certificate) *iottypes.CertificateDescription {
	return &iottypes.CertificateDescription{CertificatePem: aws.String(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})))}
}

var _ = Describe("the transport in a certificate", func() {
	BeforeEach(func() {
		test_utils.TestSetup()
		DeferCleanup(test_utils.UseTransports(
			test_utils.FakeTransport{NoFromCloud: true},
			test_utils.FakeTransport{TransportName: "other", NoFromCloud: true},
		))
	})

	It("names X.520 description, which certificates in the field carry for life", func() {
		Expect(node.TransportAttribute("fake").Type.String()).To(Equal(node.TransportOID))
		Expect(node.TransportOID).To(Equal("2.5.4.13"))
	})

	It("is refused by every admin and Wi-Fi path that takes a certificate, which only a plugin's claim may issue", func() {
		plugin := aws.ToString(describe(certWithNames(node.TransportAttribute("fake"))).CertificatePem)
		_, err := node.ValidateCAAndGetNodeId(plugin, "")
		Expect(errors.Is(err, node.ErrPluginCertificate)).To(BeTrue(), "%v", err)

		operators := aws.ToString(describe(certWithNames(pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 13}, Value: "Acme Corp"})).CertificatePem)
		Expect(node.ValidateCAAndGetNodeId(operators, "")).To(Equal("node-1"))
	})

	It("refuses a certificate and a CA whose key is weaker than AWS IoT Core takes", func() {
		weak := certPEMForKey(rsaKey(1024))
		_, err := node.ValidateCAAndGetNodeId(weak, "")
		Expect(err).To(HaveOccurred())

		edPub, edKey, err := ed25519.GenerateKey(rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		Expect(edPub).NotTo(BeNil())
		_, err = node.ValidateCAAndGetNodeId(certPEMForKey(edKey), "")
		Expect(err).To(HaveOccurred())

		strong := aws.ToString(describe(certWithNames()).CertificatePem)
		_, err = node.ValidateCAAndGetNodeId(strong, weak)
		Expect(err).To(HaveOccurred(), "a weak CA is refused before the chain is checked")
	})

	It("accepts an RSA-3072 certificate", func() {
		Expect(node.ValidateCAAndGetNodeId(certPEMForKey(rsaKey(3072)), "")).To(Equal("node-1"))
	})

	It("reads back the transport a claim wrote", func() {
		Expect(node.TransportFromCertificate(certWithNames(node.TransportAttribute("fake")))).To(Equal("fake"))
	})

	It("reads no transport from a certificate without the attribute, a plain RainMaker node", func() {
		Expect(node.TransportFromCertificate(certWithNames(pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 11}, Value: "fake"}))).To(BeEmpty(), "an operator's OU is not a transport")
	})

	DescribeTable("ignores a description that is no valid plugin name, which is the operator's own",
		func(extra ...pkix.AttributeTypeAndValue) {
			Expect(node.TransportFromCertificate(certWithNames(extra...))).To(BeEmpty())
		},
		Entry("an uppercase name", node.TransportAttribute("PorchSensor")),
		Entry("an empty name", node.TransportAttribute("")),
		Entry("a built-in transport", node.TransportAttribute("mqtt")),
		Entry("a plain word that no linked plugin is named", node.TransportAttribute("light")),
		Entry("two such words", node.TransportAttribute("light"), node.TransportAttribute("sensor")),
	)

	It("reads the transport beside an operator's description", func() {
		Expect(node.TransportFromCertificate(certWithNames(node.TransportAttribute("Porch sensor"), node.TransportAttribute("fake")))).To(Equal("fake"))
	})

	It("refuses two different plugin transports", func() {
		_, err := node.TransportFromCertificate(certWithNames(node.TransportAttribute("fake"), node.TransportAttribute("other")))
		Expect(err).To(MatchError(node.ErrInvalidTransportAttribute))
	})

	It("accepts the same transport named twice", func() {
		Expect(node.TransportFromCertificate(certWithNames(node.TransportAttribute("fake"), node.TransportAttribute("fake")))).To(Equal("fake"))
	})

})

var _ = Describe("VerifySignature", func() {
	hash := sha256.Sum256([]byte("challenge"))

	It("skips a certificate with no PEM and returns the one that verifies", func() {
		other, _ := keyAndCert()
		signer, key := keyAndCert(node.TransportAttribute("fake"))
		signature, err := ecdsa.SignASN1(rand.Reader, key, hash[:])
		Expect(err).NotTo(HaveOccurred())
		testNode := node.NewNode("node-1")
		testNode.Certificates = []*iottypes.CertificateDescription{nil, {}, describe(other), describe(signer)}
		verifying, err := testNode.VerifySignature([]byte("challenge"), signature)
		Expect(err).NotTo(HaveOccurred())
		Expect(verifying.Equal(signer)).To(BeTrue())
	})

	It("verifies a P-521 node over SHA-512 and refuses its SHA-256 signature", func() {
		key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		testNode := node.NewNode("node-1")
		testNode.Certificates = []*iottypes.CertificateDescription{{CertificatePem: aws.String(certPEMForKey(key))}}

		strong := sha512.Sum512([]byte("challenge"))
		signature, err := ecdsa.SignASN1(rand.Reader, key, strong[:])
		Expect(err).NotTo(HaveOccurred())
		_, err = testNode.VerifySignature([]byte("challenge"), signature)
		Expect(err).NotTo(HaveOccurred())

		weak, err := ecdsa.SignASN1(rand.Reader, key, hash[:])
		Expect(err).NotTo(HaveOccurred())
		_, err = testNode.VerifySignature([]byte("challenge"), weak)
		Expect(err).To(HaveOccurred())
	})

	It("verifies an RSA-3072 node's PSS signature over SHA-384 and refuses its SHA-256 signature", func() {
		key := rsaKey(3072)
		testNode := node.NewNode("node-1")
		testNode.Certificates = []*iottypes.CertificateDescription{{CertificatePem: aws.String(certPEMForKey(key))}}

		strong := sha512.Sum384([]byte("challenge"))
		signature, err := rsa.SignPSS(rand.Reader, key, crypto.SHA384, strong[:], nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = testNode.VerifySignature([]byte("challenge"), signature)
		Expect(err).NotTo(HaveOccurred())

		weak, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, hash[:], nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = testNode.VerifySignature([]byte("challenge"), weak)
		Expect(err).To(HaveOccurred())
	})

	It("refuses a signature no certificate verifies", func() {
		cert, _ := keyAndCert()
		_, otherKey := keyAndCert()
		signature, err := ecdsa.SignASN1(rand.Reader, otherKey, hash[:])
		Expect(err).NotTo(HaveOccurred())
		testNode := node.NewNode("node-1")
		testNode.Certificates = []*iottypes.CertificateDescription{nil, describe(cert)}
		_, err = testNode.VerifySignature([]byte("challenge"), signature)
		Expect(err).To(HaveOccurred())
	})
})
