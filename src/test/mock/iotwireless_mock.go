// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless/types"
)

// SentToNode records one SendDataToWirelessDevice call, so a test can assert
// what actually reached the radio rather than only that a call was made.
type SentToNode struct {
	WirelessDeviceID string
	PayloadData      string
	TransmitMode     int32
	Seq              int32
}

// IoTWirelessMock is an in-memory stand-in for AWS IoT Core for Amazon Sidewalk.
//
// Devices and profiles carry the Sidewalk blocks of the sid_provision golden vector (testdata/sidewalk/v4, the same files the Sidewalk MFG packer is checked against), with fresh keys per device, so a minted device packs into a real MFG binary. What it cannot answer honestly it fails loudly instead of inventing.
type IoTWirelessMock struct {
	mu sync.Mutex

	// Devices is keyed on wireless device id.
	Devices map[string]*types.SidewalkDevice
	// Profiles is keyed on device profile id; see AddDeviceProfile.
	Profiles map[string]*iotwireless.GetDeviceProfileOutput
	// Created records every CreateWirelessDevice that minted a device, in order.
	Created []iotwireless.CreateWirelessDeviceInput
	// Updated records every UpdateWirelessDevice that changed a device, in order.
	Updated []iotwireless.UpdateWirelessDeviceInput
	// Sent records every to-node message in order.
	Sent []SentToNode

	// Errors, when set for a call name, is returned instead of the normal
	// result -- for exercising throttling and quota-exhaustion paths.
	Errors map[string]error

	// NextDeviceID is the id handed to the next CreateWirelessDevice.
	NextDeviceID string

	seq    int
	meta   map[string]iotwireless.CreateWirelessDeviceInput
	tokens map[string]string
}

func NewIoTWirelessMock() *IoTWirelessMock {
	return &IoTWirelessMock{
		Devices:  make(map[string]*types.SidewalkDevice),
		Profiles: make(map[string]*iotwireless.GetDeviceProfileOutput),
		Errors:   make(map[string]error),
		meta:     make(map[string]iotwireless.CreateWirelessDeviceInput),
		tokens:   make(map[string]string),
	}
}

func (m *IoTWirelessMock) errFor(call string) error {
	if err, ok := m.Errors[call]; ok {
		return err
	}
	return nil
}

func sidewalkFixture(name string) ([]byte, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return nil, fmt.Errorf("cannot locate the sidewalk fixtures")
	}
	return os.ReadFile(filepath.Join(filepath.Dir(file), "testdata", "sidewalk", "v4", name))
}

// AddDeviceProfile registers a device profile under id, with the golden vector's Sidewalk block.
func (m *IoTWirelessMock) AddDeviceProfile(id string) error {
	raw, err := sidewalkFixture("get_device_profile.json")
	if err != nil {
		return err
	}
	var profile iotwireless.GetDeviceProfileOutput
	if err := json.Unmarshal(raw, &profile); err != nil {
		return err
	}
	profile.Id = aws.String(id)
	profile.Arn = aws.String("arn:aws:iotwireless:us-east-1:000000000000:DeviceProfile/" + id)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.Profiles[id] = &profile
	return nil
}

// newSidewalkDevice is the golden vector's Sidewalk block with a per-device SMSN and fresh Ed25519
// and P-256 key pairs, each written into PrivateKeys and its chain's device certificate, so no two
// devices share a key.
func newSidewalkDevice(seq int) (*types.SidewalkDevice, error) {
	raw, err := sidewalkFixture("get_wireless_device.json")
	if err != nil {
		return nil, err
	}
	var out iotwireless.GetWirelessDeviceOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	device := out.Sidewalk

	smsn, err := hex.DecodeString(aws.ToString(device.SidewalkManufacturingSn))
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint32(smsn[len(smsn)-4:], uint32(seq))
	device.SidewalkManufacturingSn = aws.String(hex.EncodeToString(smsn))

	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	p256Priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	keys := map[types.SigningAlg]struct{ priv, pub []byte }{
		types.SigningAlgEd25519: {edPriv.Seed(), edPriv.Public().(ed25519.PublicKey)},
		// Uncompressed point without its 0x04 prefix: the chain's raw X || Y.
		types.SigningAlgP256r1: {p256Priv.Bytes(), p256Priv.PublicKey().Bytes()[1:]},
	}

	device.PrivateKeys = append([]types.CertificateList(nil), device.PrivateKeys...)
	for i, key := range device.PrivateKeys {
		keyPair, ok := keys[key.SigningAlg]
		if !ok {
			return nil, fmt.Errorf("mock has no key for signing algorithm %s", key.SigningAlg)
		}
		device.PrivateKeys[i].Value = aws.String(hex.EncodeToString(keyPair.priv))
	}

	// The device certificate leads each chain: 32-byte SMSN serial, then the public key.
	device.DeviceCertificates = append([]types.CertificateList(nil), device.DeviceCertificates...)
	for i, cert := range device.DeviceCertificates {
		keyPair, ok := keys[cert.SigningAlg]
		if !ok {
			return nil, fmt.Errorf("mock has no key for signing algorithm %s", cert.SigningAlg)
		}
		chain, err := base64.StdEncoding.DecodeString(aws.ToString(cert.Value))
		if err != nil {
			return nil, err
		}
		if len(chain) < len(smsn)+len(keyPair.pub) {
			return nil, fmt.Errorf("%s fixture chain is too short", cert.SigningAlg)
		}
		copy(chain, smsn)
		copy(chain[len(smsn):], keyPair.pub)
		device.DeviceCertificates[i].Value = aws.String(base64.StdEncoding.EncodeToString(chain))
	}
	return device, nil
}

func (m *IoTWirelessMock) SendDataToWirelessDevice(
	ctx context.Context, params *iotwireless.SendDataToWirelessDeviceInput,
	optFns ...func(*iotwireless.Options),
) (*iotwireless.SendDataToWirelessDeviceOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.errFor("SendDataToWirelessDevice"); err != nil {
		return nil, err
	}
	if params == nil || params.Id == nil {
		return nil, fmt.Errorf("SendDataToWirelessDevice requires an id")
	}
	// The live API answers a call with no WirelessMetadata 400 "Please input Wireless Metadata".
	if params.WirelessMetadata == nil || params.WirelessMetadata.Sidewalk == nil {
		return nil, &types.ValidationException{Message: aws.String("Please input Wireless Metadata")}
	}
	// The service's limits (https://docs.aws.amazon.com/iot-wireless/latest/apireference/API_SendDataToWirelessDevice.html): PayloadData at most 2048 characters, Seq from 0 to 16383.
	if len(aws.ToString(params.PayloadData)) > 2048 {
		return nil, &types.ValidationException{Message: aws.String("PayloadData exceeds 2048 characters")}
	}
	if seq := params.WirelessMetadata.Sidewalk.Seq; seq != nil && (*seq < 0 || *seq > 16383) {
		return nil, &types.ValidationException{Message: aws.String("Seq must be between 0 and 16383")}
	}
	if _, ok := m.Devices[*params.Id]; !ok {
		return nil, &types.ResourceNotFoundException{Message: aws.String("wireless device not found")}
	}

	m.Sent = append(m.Sent, SentToNode{
		WirelessDeviceID: *params.Id,
		PayloadData:      aws.ToString(params.PayloadData),
		TransmitMode:     aws.ToInt32(params.TransmitMode),
		Seq:              aws.ToInt32(params.WirelessMetadata.Sidewalk.Seq),
	})

	return &iotwireless.SendDataToWirelessDeviceOutput{
		MessageId: aws.String(fmt.Sprintf("message-%d", len(m.Sent))),
	}, nil
}

// SeedDevice adds a device under id without a create call, for a test whose subject is what an already minted device does. It is not recorded in Created.
func (m *IoTWirelessMock) SeedDevice(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.Devices[id]; taken {
		return &types.ConflictException{Message: aws.String("wireless device id already in use")}
	}
	m.seq++
	device, err := newSidewalkDevice(m.seq)
	if err != nil {
		return err
	}
	m.Devices[id] = device
	m.meta[id] = iotwireless.CreateWirelessDeviceInput{}
	return nil
}

func (m *IoTWirelessMock) CreateWirelessDevice(
	ctx context.Context, params *iotwireless.CreateWirelessDeviceInput,
	optFns ...func(*iotwireless.Options),
) (*iotwireless.CreateWirelessDeviceOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.errFor("CreateWirelessDevice"); err != nil {
		return nil, err
	}

	if params == nil {
		return nil, &types.ValidationException{Message: aws.String("CreateWirelessDevice requires parameters")}
	}
	input := *params
	if err := m.validateCreate(input); err != nil {
		return nil, err
	}
	if token := aws.ToString(input.ClientRequestToken); token != "" {
		if id, seen := m.tokens[token]; seen {
			if !sameCreate(m.meta[id], input) {
				return nil, &types.ConflictException{Message: aws.String("client request token reused with different parameters")}
			}
			return createOutput(id), nil
		}
	}

	m.seq++
	id := m.NextDeviceID
	if id == "" {
		id = fmt.Sprintf("00000000-0000-4000-8000-%012d", m.seq)
	}
	m.NextDeviceID = ""
	if _, taken := m.Devices[id]; taken {
		return nil, &types.ConflictException{Message: aws.String("wireless device id already in use")}
	}

	device, err := newSidewalkDevice(m.seq)
	if err != nil {
		return nil, err
	}
	m.Devices[id] = device
	m.meta[id] = input
	m.Created = append(m.Created, input)
	if token := aws.ToString(input.ClientRequestToken); token != "" {
		m.tokens[token] = id
	}
	return createOutput(id), nil
}

func (m *IoTWirelessMock) validateCreate(input iotwireless.CreateWirelessDeviceInput) error {
	if input.Type != types.WirelessDeviceTypeSidewalk {
		return &types.ValidationException{Message: aws.String("mock supports only Type Sidewalk")}
	}
	if aws.ToString(input.DestinationName) == "" {
		return &types.ValidationException{Message: aws.String("DestinationName is required")}
	}
	if input.Sidewalk == nil || aws.ToString(input.Sidewalk.DeviceProfileId) == "" {
		return &types.ValidationException{Message: aws.String("Sidewalk.DeviceProfileId is required")}
	}
	if err := validatePositioning(input.Positioning, input.Sidewalk.Positioning); err != nil {
		return err
	}
	if _, ok := m.Profiles[aws.ToString(input.Sidewalk.DeviceProfileId)]; !ok {
		return &types.ResourceNotFoundException{Message: aws.String("device profile not found")}
	}
	return nil
}

// validatePositioning refuses what AWS documents no meaning for: positioning enabled with nowhere to send a position.
func validatePositioning(status types.PositioningConfigStatus, positioning *types.SidewalkPositioning) error {
	if status == types.PositioningConfigStatusEnabled && (positioning == nil || aws.ToString(positioning.DestinationName) == "") {
		return &types.ValidationException{Message: aws.String("mock requires Sidewalk.Positioning.DestinationName with Positioning Enabled")}
	}
	return nil
}

func sameCreate(a, b iotwireless.CreateWirelessDeviceInput) bool {
	return aws.ToString(a.Name) == aws.ToString(b.Name) && a.Positioning == b.Positioning &&
		aws.ToString(a.DestinationName) == aws.ToString(b.DestinationName) &&
		a.Sidewalk != nil && b.Sidewalk != nil &&
		aws.ToString(a.Sidewalk.DeviceProfileId) == aws.ToString(b.Sidewalk.DeviceProfileId)
}

func createOutput(id string) *iotwireless.CreateWirelessDeviceOutput {
	return &iotwireless.CreateWirelessDeviceOutput{
		Id:  aws.String(id),
		Arn: aws.String("arn:aws:iotwireless:us-east-1:000000000000:WirelessDevice/" + id),
	}
}

func (m *IoTWirelessMock) GetWirelessDevice(
	ctx context.Context, params *iotwireless.GetWirelessDeviceInput,
	optFns ...func(*iotwireless.Options),
) (*iotwireless.GetWirelessDeviceOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.errFor("GetWirelessDevice"); err != nil {
		return nil, err
	}
	if params == nil || aws.ToString(params.Identifier) == "" {
		return nil, &types.ValidationException{Message: aws.String("Identifier is required")}
	}

	id := aws.ToString(params.Identifier)
	switch params.IdentifierType {
	case types.WirelessDeviceIdTypeWirelessDeviceId:
	case types.WirelessDeviceIdTypeSidewalkManufacturingSn:
		id = ""
		for devID, device := range m.Devices {
			if aws.ToString(device.SidewalkManufacturingSn) == aws.ToString(params.Identifier) {
				id = devID
			}
		}
	case "":
		return nil, &types.ValidationException{Message: aws.String("IdentifierType is required")}
	default:
		return nil, &types.ValidationException{Message: aws.String("mock does not support IdentifierType " + string(params.IdentifierType))}
	}

	device, ok := m.Devices[id]
	if !ok {
		return nil, &types.ResourceNotFoundException{Message: aws.String("wireless device not found")}
	}
	sidewalk := *device
	sidewalk.DeviceCertificates = append([]types.CertificateList(nil), device.DeviceCertificates...)
	sidewalk.PrivateKeys = append([]types.CertificateList(nil), device.PrivateKeys...)
	meta := m.meta[id]
	if meta.Sidewalk != nil {
		sidewalk.DeviceProfileId = meta.Sidewalk.DeviceProfileId
		sidewalk.Positioning = meta.Sidewalk.Positioning
	}
	return &iotwireless.GetWirelessDeviceOutput{
		Id:              aws.String(id),
		Arn:             createOutput(id).Arn,
		Name:            meta.Name,
		DestinationName: meta.DestinationName,
		Positioning:     meta.Positioning,
		Type:            types.WirelessDeviceTypeSidewalk,
		Sidewalk:        &sidewalk,
	}, nil
}

// UpdateWirelessDevice supports only what a caller changes, the positioning.
func (m *IoTWirelessMock) UpdateWirelessDevice(
	ctx context.Context, params *iotwireless.UpdateWirelessDeviceInput,
	optFns ...func(*iotwireless.Options),
) (*iotwireless.UpdateWirelessDeviceOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.errFor("UpdateWirelessDevice"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.Id)
	if _, ok := m.Devices[id]; !ok {
		return nil, &types.ResourceNotFoundException{Message: aws.String("wireless device not found")}
	}
	if params.Name != nil || params.Description != nil || params.DestinationName != nil || params.LoRaWAN != nil {
		return nil, &types.ValidationException{Message: aws.String("mock updates only the positioning")}
	}
	var positioning *types.SidewalkPositioning
	if params.Sidewalk != nil {
		positioning = params.Sidewalk.Positioning
	}
	if err := validatePositioning(params.Positioning, positioning); err != nil {
		return nil, err
	}
	meta := m.meta[id]
	meta.Positioning = params.Positioning
	sidewalk := types.SidewalkCreateWirelessDevice{}
	if meta.Sidewalk != nil {
		sidewalk = *meta.Sidewalk
	}
	sidewalk.Positioning = positioning
	meta.Sidewalk = &sidewalk
	m.meta[id] = meta
	m.Updated = append(m.Updated, *params)
	return &iotwireless.UpdateWirelessDeviceOutput{}, nil
}

func (m *IoTWirelessMock) DeleteWirelessDevice(
	ctx context.Context, params *iotwireless.DeleteWirelessDeviceInput,
	optFns ...func(*iotwireless.Options),
) (*iotwireless.DeleteWirelessDeviceOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.errFor("DeleteWirelessDevice"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.Id)
	if _, ok := m.Devices[id]; !ok {
		return nil, &types.ResourceNotFoundException{Message: aws.String("wireless device not found")}
	}
	delete(m.Devices, id)
	delete(m.meta, id)
	return &iotwireless.DeleteWirelessDeviceOutput{}, nil
}

func (m *IoTWirelessMock) GetDeviceProfile(
	ctx context.Context, params *iotwireless.GetDeviceProfileInput,
	optFns ...func(*iotwireless.Options),
) (*iotwireless.GetDeviceProfileOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.errFor("GetDeviceProfile"); err != nil {
		return nil, err
	}
	profile, ok := m.Profiles[aws.ToString(params.Id)]
	if !ok {
		return nil, &types.ResourceNotFoundException{Message: aws.String("device profile not found")}
	}
	out := *profile
	return &out, nil
}

// Reset clears every device, profile and recorded call. Device ids keep counting, so none is reused.
func (m *IoTWirelessMock) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Devices = make(map[string]*types.SidewalkDevice)
	m.Profiles = make(map[string]*iotwireless.GetDeviceProfileOutput)
	m.Created = nil
	m.Updated = nil
	m.Sent = nil
	m.Errors = make(map[string]error)
	m.NextDeviceID = ""
	m.meta = make(map[string]iotwireless.CreateWirelessDeviceInput)
	m.tokens = make(map[string]string)
}
