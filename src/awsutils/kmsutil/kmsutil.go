// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package kmsutil adapts an AWS KMS asymmetric key to crypto.Signer, so the private key
// never exists in this process. See docs/en/specs/assisted-claiming.md.
package kmsutil

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"io"
	"sync"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kms_types "github.com/aws/aws-sdk-go-v2/service/kms/types"
)

var publicKeyCache sync.Map

type Signer struct {
	ctx       context.Context
	keyID     string
	pub       crypto.PublicKey
	algorithm kms_types.SigningAlgorithmSpec
	hash      crypto.Hash
}

// kmsPublicKey is what the cache holds: the public half and the key spec KMS reported for it.
type kmsPublicKey struct {
	pub  crypto.PublicKey
	spec kms_types.KeySpec
}

// signing is the one algorithm a Signer uses for a key spec, and the digest it takes.
type signing struct {
	algorithm kms_types.SigningAlgorithmSpec
	hash      crypto.Hash
}

// ecdsaSigning pairs each NIST curve with the hash of matching strength, as crypto/x509 does when it picks a signature algorithm for an ECDSA key.
var ecdsaSigning = map[kms_types.KeySpec]signing{
	kms_types.KeySpecEccNistP256: {kms_types.SigningAlgorithmSpecEcdsaSha256, crypto.SHA256},
	kms_types.KeySpecEccNistP384: {kms_types.SigningAlgorithmSpecEcdsaSha384, crypto.SHA384},
	kms_types.KeySpecEccNistP521: {kms_types.SigningAlgorithmSpecEcdsaSha512, crypto.SHA512},
}

// NewSigner signs with an ECDSA KMS key on P-256, P-384 or P-521, taking the algorithm from the key's own spec.
func NewSigner(ctx context.Context, keyID string) (*Signer, error) {
	if keyID == "" {
		return nil, rmerror.NewRMError(nil, "kms key id is empty")
	}
	key, err := cachedPublicKey(ctx, keyID)
	if err != nil {
		return nil, err
	}
	how, ok := ecdsaSigning[key.spec]
	if !ok {
		return nil, rmerror.NewRMError(nil, fmt.Sprintf("KMS key %s has spec %s, expected an ECC NIST curve", keyID, key.spec))
	}
	return &Signer{ctx: ctx, keyID: keyID, pub: key.pub, algorithm: how.algorithm, hash: how.hash}, nil
}

// NewRSASigner needs only kms:Sign: minting reads no public half (the JWKS is published
// from RSAPublicKey by publish_discovery), so the key spec is enforced by KMS itself at
// Sign, keeping kms:GetPublicKey off every token-minting lambda.
func NewRSASigner(ctx context.Context, keyID string) (*Signer, error) {
	if keyID == "" {
		return nil, rmerror.NewRMError(nil, "kms key id is empty")
	}
	return &Signer{ctx: ctx, keyID: keyID, algorithm: kms_types.SigningAlgorithmSpecRsassaPkcs1V15Sha256, hash: crypto.SHA256}, nil
}

// cachedPublicKey fetches a key's public half and spec once per execution environment.
func cachedPublicKey(ctx context.Context, keyID string) (kmsPublicKey, error) {
	if cached, ok := publicKeyCache.Load(keyID); ok {
		return cached.(kmsPublicKey), nil
	}
	key, err := publicKey(ctx, keyID)
	if err != nil {
		return kmsPublicKey{}, err
	}
	publicKeyCache.Store(keyID, key)
	return key, nil
}

func publicKey(ctx context.Context, keyID string) (kmsPublicKey, error) {
	out, err := awscommon.GetKMSClient().GetPublicKey(ctx, &kms.GetPublicKeyInput{
		KeyId: aws.String(keyID),
	})
	if err != nil {
		return kmsPublicKey{}, rmerror.NewRMError(err, "failed to fetch KMS public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(out.PublicKey)
	if err != nil {
		return kmsPublicKey{}, rmerror.NewRMError(err, "failed to parse KMS public key")
	}

	return kmsPublicKey{pub: parsed, spec: out.KeySpec}, nil
}

func (s *Signer) Public() crypto.PublicKey {
	return s.pub
}

func (s *Signer) KeyID() string {
	return s.keyID
}

func (s *Signer) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts == nil || opts.HashFunc() != s.hash {
		return nil, rmerror.NewRMError(nil, fmt.Sprintf("this KMS key signs %s digests only", s.hash))
	}
	if len(digest) != s.hash.Size() {
		return nil, rmerror.NewRMError(nil, fmt.Sprintf("expected a %d-byte digest, got %d", s.hash.Size(), len(digest)))
	}

	out, err := awscommon.GetKMSClient().Sign(s.ctx, &kms.SignInput{
		KeyId:            aws.String(s.keyID),
		Message:          digest,
		MessageType:      kms_types.MessageTypeDigest,
		SigningAlgorithm: s.algorithm,
	})
	if err != nil {
		return nil, rmerror.NewRMError(err, "kms sign failed")
	}

	return out.Signature, nil
}

func RSAPublicKey(ctx context.Context, keyID string) (*rsa.PublicKey, error) {
	key, err := publicKey(ctx, keyID)
	if err != nil {
		return nil, err
	}
	if key.spec != kms_types.KeySpecRsa2048 {
		return nil, rmerror.NewRMError(nil, fmt.Sprintf("KMS key %s has spec %s, expected %s", keyID, key.spec, kms_types.KeySpecRsa2048))
	}
	rsaPub, ok := key.pub.(*rsa.PublicKey)
	if !ok {
		return nil, rmerror.NewRMError(nil, "KMS public key is not RSA")
	}
	return rsaPub, nil
}

func ResetPublicKeyCache() {
	publicKeyCache.Range(func(k, _ any) bool {
		publicKeyCache.Delete(k)
		return true
	})
}

var _ crypto.Signer = (*Signer)(nil)
