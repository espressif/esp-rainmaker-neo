// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Package mfg builds the Sidewalk manufacturing (MFG) binary a device flashes, from the GetWirelessDevice and GetDeviceProfile responses, byte for byte as Amazon's sid_provision tool writes it for espressif/esp32c6.

The binary is "SID0", the TLV version (u32), then one TLV per tag from 4 to 38: tag (u16), length (u16), value, padded with 0xFF to 4 bytes. Everything is big-endian.

The certificate chains are Amazon's own layout, not X.509: six certificates (device, dak, product, man, sw, root), each serial || public key || signature. The device serial is the SMSN. The other serials are 4 bytes unless their little-endian u32 has top nibble 0xB.

Pack is stricter than the tool, which only warns: SMSN, application server key and APID must have their exact sizes, and both chains must belong to the device's SMSN.
*/
package mfg

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless"
	iotwirelesstypes "github.com/aws/aws-sdk-go-v2/service/iotwireless/types"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

const (
	magic       = "SID0"
	tlvVersion  = 8
	firstTag    = 4 // SMSN; tags 1-3 and 39 are never written
	smsnSize    = 32
	keySize     = 32 // private keys, Ed25519 public keys, application server key
	p256PubSize = 64 // raw X || Y
	sigSize     = 64 // raw r || s
	shortSerial = 4
	apidSize    = 4
	chainLen    = 6 // device, dak, product, man, sw, root
	rootCert    = chainLen - 1
)

var (
	ErrMissingSidewalk     = errors.New("mfg: response carries no Sidewalk block")
	ErrInvalidSMSN         = errors.New("mfg: SidewalkManufacturingSn is not 32 bytes of hex")
	ErrInvalidAppServerKey = errors.New("mfg: ApplicationServerPublicKey is not 32 bytes of hex")
	ErrMissingCertificate  = errors.New("mfg: no device certificate for the signing algorithm")
	ErrMissingPrivateKey   = errors.New("mfg: no private key for the signing algorithm")
	ErrInvalidPrivateKey   = errors.New("mfg: private key is not 32 bytes of hex")
	ErrInvalidChain        = errors.New("mfg: certificate chain is not the Sidewalk layout")
	ErrSMSNMismatch        = errors.New("mfg: certificate chain belongs to another SMSN")
	ErrMissingDeviceTypeID = errors.New("mfg: no DakCertificateMetadata entry carries a DeviceTypeId")
	ErrInvalidAPID         = errors.New("mfg: APID is not 4 ASCII characters")
	ErrInvalidPublicKey    = errors.New("mfg: device P-256 public key is not a curve point")
)

type cert struct {
	serial, pub, sig []byte
}

// Pack returns the MFG binary for one Sidewalk device. It holds both device private keys.
func Pack(device *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) ([]byte, error) {
	if device == nil || device.Sidewalk == nil {
		return nil, ErrMissingSidewalk
	}
	appKey, apid, err := profileFields(profile)
	if err != nil {
		return nil, err
	}
	sidewalkDevice := device.Sidewalk

	smsn, err := decodeHex(sidewalkDevice.SidewalkManufacturingSn, smsnSize, ErrInvalidSMSN)
	if err != nil {
		return nil, err
	}
	edPriv, err := privateKey(sidewalkDevice.PrivateKeys, iotwirelesstypes.SigningAlgEd25519)
	if err != nil {
		return nil, err
	}
	p256Priv, err := privateKey(sidewalkDevice.PrivateKeys, iotwirelesstypes.SigningAlgP256r1)
	if err != nil {
		return nil, err
	}
	edChain, err := deviceChain(sidewalkDevice, iotwirelesstypes.SigningAlgEd25519, keySize, smsn)
	if err != nil {
		return nil, err
	}
	p256Chain, err := deviceChain(sidewalkDevice, iotwirelesstypes.SigningAlgP256r1, p256PubSize, smsn)
	if err != nil {
		return nil, err
	}

	// In tag order from firstTag. The root's serial and signature are not stored.
	values := [][]byte{smsn, appKey, edPriv, edChain[0].pub, edChain[0].sig, p256Priv, p256Chain[0].pub, p256Chain[0].sig}
	for i := 1; i < rootCert; i++ {
		values = append(values, edChain[i].pub, edChain[i].sig, edChain[i].serial, p256Chain[i].pub, p256Chain[i].sig, p256Chain[i].serial)
	}
	values = append(values, edChain[rootCert].pub, p256Chain[rootCert].pub, apid)

	out := binary.BigEndian.AppendUint32([]byte(magic), tlvVersion)
	for i, value := range values {
		out = binary.BigEndian.AppendUint16(out, uint16(firstTag+i))
		out = binary.BigEndian.AppendUint16(out, uint16(len(value))) //nolint:gosec // G115: every value is a fixed-size key, signature, serial or id, far below 64 KiB
		out = append(out, value...)
		for len(out)%4 != 0 {
			out = append(out, 0xFF)
		}
	}
	return out, nil
}

// CheckProfile checks the profile fields Pack needs, so a bad profile fails before a device is minted against it.
func CheckProfile(profile *iotwireless.GetDeviceProfileOutput) error {
	_, _, err := profileFields(profile)
	return err
}

// profileFields returns the application server key and the APID Pack writes from the profile.
func profileFields(profile *iotwireless.GetDeviceProfileOutput) (appKey, apid []byte, err error) {
	if profile == nil || profile.Sidewalk == nil {
		return nil, nil, ErrMissingSidewalk
	}
	appKey, err = decodeHex(profile.Sidewalk.ApplicationServerPublicKey, keySize, ErrInvalidAppServerKey)
	if err != nil {
		return nil, nil, err
	}
	apid, err = apidFrom(profile.Sidewalk.DakCertificateMetadata)
	if err != nil {
		return nil, nil, err
	}
	return appKey, apid, nil
}

// DevicePublicKey returns the device's P-256 public key from its P256r1 certificate chain.
func DevicePublicKey(device *iotwireless.GetWirelessDeviceOutput) (*ecdsa.PublicKey, error) {
	if device == nil || device.Sidewalk == nil {
		return nil, ErrMissingSidewalk
	}
	smsn, err := decodeHex(device.Sidewalk.SidewalkManufacturingSn, smsnSize, ErrInvalidSMSN)
	if err != nil {
		return nil, err
	}
	chain, err := deviceChain(device.Sidewalk, iotwirelesstypes.SigningAlgP256r1, p256PubSize, smsn)
	if err != nil {
		return nil, err
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{0x04}, chain[0].pub...))
	if err != nil {
		return nil, rmerror.NewRMError(ErrInvalidPublicKey, err.Error())
	}
	return pub, nil
}

// decodeHex decodes exactly size bytes of hex, failing with invalid.
func decodeHex(encoded *string, size int, invalid error) ([]byte, error) {
	if encoded == nil {
		return nil, rmerror.NewRMError(invalid, "missing")
	}
	decoded, err := hex.DecodeString(*encoded)
	if err != nil {
		return nil, rmerror.NewRMError(invalid, err.Error())
	}
	if len(decoded) != size {
		return nil, rmerror.NewRMError(invalid, fmt.Sprintf("%d bytes", len(decoded)))
	}
	return decoded, nil
}

// pick returns the first entry for alg, as sid_provision does.
func pick(list []iotwirelesstypes.CertificateList, alg iotwirelesstypes.SigningAlg) (string, bool) {
	for _, entry := range list {
		if entry.SigningAlg == alg {
			return aws.ToString(entry.Value), entry.Value != nil
		}
	}
	return "", false
}

func privateKey(list []iotwirelesstypes.CertificateList, alg iotwirelesstypes.SigningAlg) ([]byte, error) {
	keyHex, ok := pick(list, alg)
	if !ok {
		return nil, rmerror.NewRMError(ErrMissingPrivateKey, string(alg))
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, rmerror.NewRMError(ErrInvalidPrivateKey, fmt.Sprintf("%s: %v", alg, err))
	}
	// A P-256 scalar may come with a leading zero byte; sid_provision drops it.
	if alg == iotwirelesstypes.SigningAlgP256r1 && len(key) == keySize+1 && key[0] == 0 {
		key = key[1:]
	}
	if len(key) != keySize {
		return nil, rmerror.NewRMError(ErrInvalidPrivateKey, fmt.Sprintf("%s is %d bytes", alg, len(key)))
	}
	return key, nil
}

func deviceChain(sidewalkDevice *iotwirelesstypes.SidewalkDevice, alg iotwirelesstypes.SigningAlg, pubSize int, smsn []byte) ([chainLen]cert, error) {
	encodedChain, ok := pick(sidewalkDevice.DeviceCertificates, alg)
	if !ok {
		return [chainLen]cert{}, rmerror.NewRMError(ErrMissingCertificate, string(alg))
	}
	chain, err := parseChain(encodedChain, pubSize)
	if err != nil {
		return chain, rmerror.NewRMError(err, fmt.Sprintf("%s: %v", alg, err))
	}
	if !bytes.Equal(chain[0].serial, smsn) {
		return chain, rmerror.NewRMError(ErrSMSNMismatch, string(alg))
	}
	return chain, nil
}

func parseChain(b64 string, pubSize int) ([chainLen]cert, error) {
	var chain [chainLen]cert
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return chain, rmerror.NewRMError(ErrInvalidChain, err.Error())
	}
	for i := range chain {
		serialSize := smsnSize
		if i > 0 {
			if len(raw) < shortSerial {
				return chain, rmerror.NewRMError(ErrInvalidChain, fmt.Sprintf("ends in certificate %d", i))
			}
			serialSize = serialLen(raw)
		}
		size := serialSize + pubSize + sigSize
		if len(raw) < size {
			return chain, rmerror.NewRMError(ErrInvalidChain, fmt.Sprintf("ends in certificate %d", i))
		}
		chain[i] = cert{serial: raw[:serialSize], pub: raw[serialSize : serialSize+pubSize], sig: raw[serialSize+pubSize : size]}
		raw = raw[size:]
	}
	if len(raw) != 0 {
		return chain, rmerror.NewRMError(ErrInvalidChain, fmt.Sprintf("%d bytes after the root certificate", len(raw)))
	}
	return chain, nil
}

// serialLen is the length of a non-device serial: 4, or the long form when the top nibble is 0xB.
func serialLen(raw []byte) int {
	serial := binary.LittleEndian.Uint32(raw)
	if serial&0xF0000000 == 0xB0000000 {
		return int((serial>>16)&0x7F) + 2
	}
	return shortSerial
}

// apidFrom takes the last 4 characters of the first DeviceTypeId, case kept, as sid_provision does. It never reads ApId.
func apidFrom(dak []iotwirelesstypes.DakCertificateMetadata) ([]byte, error) {
	for _, metadata := range dak {
		id := aws.ToString(metadata.DeviceTypeId)
		if id == "" {
			continue
		}
		if len(id) < apidSize {
			return nil, rmerror.NewRMError(ErrInvalidAPID, fmt.Sprintf("%q", id))
		}
		apid := []byte(id[len(id)-apidSize:])
		for _, char := range apid {
			if char >= 0x80 {
				return nil, rmerror.NewRMError(ErrInvalidAPID, fmt.Sprintf("%q", id))
			}
		}
		return apid, nil
	}
	return nil, ErrMissingDeviceTypeID
}
