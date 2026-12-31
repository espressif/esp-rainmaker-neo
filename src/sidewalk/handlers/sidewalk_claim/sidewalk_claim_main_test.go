// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/iot"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless"
	iotwirelesstypes "github.com/aws/aws-sdk-go-v2/service/iotwireless/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rs/zerolog"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/kmsutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/mfg"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/sidewalktest"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestSidewalkClaimHandler(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Sidewalk Claim Handler Suite")
}

var errThroughputExceeded = errors.New("ProvisionedThroughputExceededException")

// claimed is a claim response and the wireless device whose keys it carries.
type claimed struct {
	ClaimResponse
	WirelessDeviceID string
}

var _ = Describe("Sidewalk Claim", func() {
	var (
		ctx      context.Context
		wireless *mock.IoTWirelessMock
		iotMock  *mock.IoTClientMock
		kmsMock  *mock.MockKMS
		caPEM    string
		callerID string
	)

	const (
		caller    = "sidewalk-caller-a"
		profileID = "test-device-profile"
		// profileParameter is where the deployment names its device profile, read at claim time.
		profileParameter = "/rmng/sidewalk/device-profile-id"
		destination      = "test-sidewalk-destination"
		locationDest     = "test-sidewalk-location"
		testMac          = "AA:BB:CC:DD:EE:FF"
		normMac          = "AABBCCDDEEFF"
		seededNode       = "00000000-0000-4000-8000-0000000000aa"
		groupID          = "group-of-the-caller"
		deployment       = "test-deployment"
		kmsKey           = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca"
		caID             = "claiming-ca-1"
	)

	makeRequest := func(userID, body string) events.APIGatewayProxyRequest {
		return events.APIGatewayProxyRequest{
			HTTPMethod: http.MethodPost,
			Resource:   claimResource,
			Path:       "/v1/sidewalk/claim",
			Body:       body,
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID:             userID,
					CognitoAuthenticationProvider: test_utils.OIDCAuthProvider(userID),
				},
			},
		}
	}

	macBody := func(mac string) string {
		body, err := json.Marshal(map[string]string{"mac_addr": mac})
		Expect(err).To(BeNil())
		return string(body)
	}

	claimMac := func(mac string) events.APIGatewayProxyResponse {
		resp, err := handleRequest(ctx, makeRequest(caller, macBody(mac)))
		ExpectWithOffset(1, err).To(BeNil())
		return resp
	}

	// decode also finds the device whose keys the response carries, by the SMSN its binary opens with, as the network does.
	decode := func(resp events.APIGatewayProxyResponse) claimed {
		ExpectWithOffset(1, resp.StatusCode).To(Equal(http.StatusOK), resp.Body)
		var out claimed
		ExpectWithOffset(1, json.Unmarshal([]byte(resp.Body), &out.ClaimResponse)).To(Succeed())
		bin, err := base64.StdEncoding.DecodeString(out.MfgBinaryB64)
		ExpectWithOffset(1, err).To(BeNil())
		// "SID0", the TLV version (u32), the SMSN's tag and length (u16 each), then its 32 bytes.
		ExpectWithOffset(1, len(bin)).To(BeNumerically(">=", 44))
		smsn := hex.EncodeToString(bin[12:44])
		var matches []string
		for id, device := range wireless.Devices {
			if strings.EqualFold(aws.ToString(device.SidewalkManufacturingSn), smsn) {
				matches = append(matches, id)
			}
		}
		ExpectWithOffset(1, matches).To(HaveLen(1), "devices with the binary's SMSN")
		out.WirelessDeviceID = matches[0]
		return out
	}

	// sameDevice drops the certificate, which every claim issues anew.
	sameDevice := func(out claimed) claimed {
		out.Certificate = ""
		return out
	}

	systemCtx := func() *rmngctx.RmngContext { return rmngctx.NewRmngContext(utils.NewSystemActor()) }
	wifiRecord := func() node_details_db.NodeDetails {
		details := node_details_db.NewNodeDetails(seededNode, "", nil, nil)
		details.RegTs, details.AdminID = 1, callerID
		return details
	}

	record := func(nodeID string) *node_details_db.NodeDetails {
		details, err := sidewalktest.Record(nodeID)
		ExpectWithOffset(1, err).To(BeNil())
		return details
	}

	// transportOf is the record's transport, mqtt when it names none.
	transportOf := func(nodeID string) string { return record(nodeID).CloudTransport() }

	aliasSW := func(nodeID string) string {
		return record(nodeID).Alias(alias)
	}

	reservation := func() *node_id_reservation_db.ReservationEntry {
		readCtx := rmngctx.NewRmngContext(user.NewUser("reader"))
		readCtx.SetAllow(utils.NodeAdminGetReservation, normMac)
		entry, err := node_id_reservation_db.NewNodeIDReservationsDB(readCtx).GetReservation(callerID, normMac)
		ExpectWithOffset(1, err).To(BeNil())
		return entry
	}

	reservedNode := func() string {
		entry := reservation()
		ExpectWithOffset(1, entry).NotTo(BeNil())
		return entry.NodeID
	}

	// activeCertificates counts the registered certificates that still authenticate, on a thing or not.
	activeCertificates := func() int {
		active := 0
		for _, c := range iotMock.GetCertificatesDirect() {
			if iotMock.VerifyCertificateActive(c.Cert) {
				active++
			}
		}
		return active
	}

	// reserve gives the caller's MAC a known node id, so a test can seed that node before claiming.
	reserve := func(nodeID string) {
		seedCtx := rmngctx.NewRmngContext(user.NewUser("seed"))
		seedCtx.SetAllow(utils.NodeAdminReserveID, normMac)
		ExpectWithOffset(1, node_id_reservation_db.NewNodeIDReservationsDB(seedCtx).CreateReservation(
			node_id_reservation_db.ReservationEntry{MacAddr: normMac, ClaimantID: callerID, NodeID: nodeID})).To(Succeed())
	}

	deviceAndProfile := func(wirelessDeviceID string) (*iotwireless.GetWirelessDeviceOutput, *iotwireless.GetDeviceProfileOutput) {
		device, err := wireless.GetWirelessDevice(context.Background(), &iotwireless.GetWirelessDeviceInput{
			Identifier: aws.String(wirelessDeviceID), IdentifierType: iotwirelesstypes.WirelessDeviceIdTypeWirelessDeviceId,
		})
		ExpectWithOffset(1, err).To(BeNil())
		profile, err := wireless.GetDeviceProfile(context.Background(), &iotwireless.GetDeviceProfileInput{Id: aws.String(profileID)})
		ExpectWithOffset(1, err).To(BeNil())
		return device, profile
	}

	// thingCertificates is every certificate attached to the node's thing.
	thingCertificates := func(nodeID string) []string {
		thing, ok := iotMock.GetThingDirect(nodeID)
		ExpectWithOffset(1, ok).To(BeTrue(), "no thing")
		return thing.CertificateIds
	}

	resetProfile := func() { awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).ProfileReset() }

	// profiled is every DynamoDB read and write since resetProfile, and the writes to the node record among them.
	profiled := func() (reads, writes, recordWrites int) {
		profile := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).ProfileGet()
		reads, writes = profile.TotalCounts()
		return reads, writes, profile.Accesses[node_details_db.NodeDetailsTable].WriteCount
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		_, callerCtx := test_utils.SetupTestNonAdminUser(ctx, caller, "caller-a@example.com")
		callerID = callerCtx.GetID()

		wireless = mock.NewIoTWirelessMock()
		Expect(wireless.AddDeviceProfile(profileID)).To(Succeed())
		awscommon.SetIoTWirelessClient(wireless)
		iotMock = awscommon.GetIoTClient().(*mock.IoTClientMock)

		// A real issuer over an in-memory key, so the certificates these specs inspect are genuinely signed.
		kmsMock = mock.NewMockKMS()
		kmsMock.AddKey(kmsKey)
		awscommon.SetKMSClient(kmsMock)
		kmsutil.ResetPublicKeyCache()
		signer, err := kmsutil.NewSigner(ctx, kmsKey)
		Expect(err).To(BeNil())
		caPEM, err = certissuer.NewSelfSignedCA("RMNG Claiming CA", certissuer.Subject{}, signer, 20*365*24*time.Hour)
		Expect(err).To(BeNil())
		issuer, err := certissuer.NewSigningIssuer(caPEM, signer)
		Expect(err).To(BeNil())
		original := claim.BuildIssuer
		claim.BuildIssuer = func(context.Context) (certissuer.Issuer, string, error) { return issuer, caID, nil }
		DeferCleanup(func() { claim.BuildIssuer = original })

		Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
			Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: claim.DefaultMaxNodesPerClaimant})).To(Succeed())

		// A configured deployment; the empty cases are covered on their own below.
		os.Setenv(deviceProfileParameterEnv, profileParameter)
		Expect(ssmutil.StoreParameterSecure(ctx, profileParameter, profileID)).To(Succeed())
		Expect(ssmutil.ClearCachedParameter(profileParameter)).To(Succeed())
		os.Setenv(fromNodeDestinationNameEnv, destination)
		os.Setenv(locationDestinationNameEnv, locationDest)
		os.Setenv(deploymentTagEnv, deployment)
		DeferCleanup(func() {
			Expect(ssmutil.ClearCachedParameter(profileParameter)).To(Succeed())
			os.Unsetenv(deviceProfileParameterEnv)
			os.Unsetenv(fromNodeDestinationNameEnv)
			os.Unsetenv(locationDestinationNameEnv)
			os.Unsetenv(deploymentTagEnv)
		})
	})

	Describe("validation", func() {
		It("should reject an unauthenticated caller", func() {
			req := makeRequest(caller, macBody(testMac))
			req.RequestContext.Identity = events.APIGatewayRequestIdentity{}

			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		})

		It("should reject a body with no mac_addr", func() {
			resp, err := handleRequest(ctx, makeRequest(caller, `{}`))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		})

		It("should reject a mac_addr that is not hexadecimal", func() {
			Expect(claimMac("ZZ:BB:CC:DD:EE:FF").StatusCode).To(Equal(http.StatusBadRequest))
		})

		It("should reject a mac_addr of the wrong length", func() {
			resp, err := handleRequest(ctx, macRequestOfLength(caller, "AABBCC"))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		})

		It("should report unavailable, minting nothing, when the device profile parameter is missing from SSM", func() {
			Expect(ssmutil.DeleteParameter(ctx, profileParameter)).To(Succeed())
			Expect(ssmutil.ClearCachedParameter(profileParameter)).To(Succeed())

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(wireless.Created).To(BeEmpty())
		})

		DescribeTable("should report unavailable, minting nothing, when the deployment is not configured",
			func(env string) {
				os.Unsetenv(env)

				Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusServiceUnavailable))
				Expect(wireless.Created).To(BeEmpty())
			},
			Entry("no device profile parameter", deviceProfileParameterEnv),
			Entry("no destination", fromNodeDestinationNameEnv),
			Entry("no location destination", locationDestinationNameEnv),
			Entry("no deployment tag", deploymentTagEnv),
		)

		It("should 404 when claiming is off, minting nothing", func() {
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{})).To(Succeed())

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusNotFound))
			Expect(wireless.Created).To(BeEmpty())
		})

		It("should 404 under a mode other than user_authenticated, minting nothing", func() {
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
				Mode: claim.VariantDeviceAttested.Mode()})).To(Succeed())

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusNotFound))
			Expect(wireless.Created).To(BeEmpty())
		})

		It("should reject a method other than POST", func() {
			req := makeRequest(caller, macBody(testMac))
			req.HTTPMethod = http.MethodGet

			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})

		It("should 404 a resource this handler does not serve", func() {
			req := makeRequest(caller, macBody(testMac))
			req.Resource = "/v1/sidewalk/claim/verify"

			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		})

		It("should never return a non-nil error, whatever it is given", func() {
			// A non-nil error makes API Gateway emit a 502 with no body, losing the status and the message.
			_, err := handleRequest(ctx, makeRequest(caller, "not json at all"))
			Expect(err).To(BeNil())
		})
	})

	Describe("first mint", func() {
		It("should mint a device, return its MFG binary and name it on the node record", func() {
			resp := claimMac(testMac)
			out := decode(resp)

			Expect(wireless.Created).To(HaveLen(1))
			created := wireless.Created[0]
			Expect(aws.ToString(created.Name)).To(Equal(out.NodeID))
			Expect(aws.ToString(created.DestinationName)).To(Equal(destination))
			Expect(aws.ToString(created.Sidewalk.DeviceProfileId)).To(Equal(profileID))
			Expect(created.Positioning).To(Equal(iotwirelesstypes.PositioningConfigStatusEnabled))
			Expect(aws.ToString(created.Sidewalk.Positioning.DestinationName)).To(Equal(locationDest))
			Expect(aws.ToString(created.ClientRequestToken)).NotTo(BeEmpty())
			Expect(created.Tags).To(ContainElement(iotwirelesstypes.Tag{Key: aws.String(nodeIDTag), Value: aws.String(out.NodeID)}))
			Expect(created.Tags).To(ContainElement(iotwirelesstypes.Tag{Key: aws.String(managedByTag), Value: aws.String(managedByValue)}))
			Expect(created.Tags).To(ContainElement(iotwirelesstypes.Tag{Key: aws.String(deploymentTagKey), Value: aws.String(deployment)}))

			bin, err := base64.StdEncoding.DecodeString(out.MfgBinaryB64)
			Expect(err).To(BeNil())
			Expect(string(bin[:4])).To(Equal("SID0"))
			Expect(binary.BigEndian.Uint32(bin[4:8])).To(Equal(uint32(8)))
			device, profile := deviceAndProfile(out.WirelessDeviceID)
			Expect(mfg.Pack(device, profile)).To(Equal(bin))
			// Only what the app writes to the device: the SMSN is in the binary, and the device never needs AWS's id.
			var fields map[string]any
			Expect(json.Unmarshal([]byte(resp.Body), &fields)).To(Succeed())
			Expect(fields).To(And(HaveLen(4), HaveKey("node_id"), HaveKey("mfg_binary_b64"),
				HaveKey("certificate"), HaveKey("ca_certificate")))

			Expect(aliasSW(out.NodeID)).To(Equal(out.WirelessDeviceID))
			Expect(wireless.Created).To(HaveLen(1))
		})

		It("should write the node record twice, the cloud transport and the device, in eight reads and four writes", func() {
			resetProfile()
			decode(claimMac(testMac))

			reads, writes, recordWrites := profiled()
			Expect(reads).To(Equal(8), "the caller, the reservation, the caller's quota override and reservation count, the record three times, and the group row")
			Expect(writes).To(Equal(4), "the reservation, its CA, and the record twice")
			Expect(recordWrites).To(Equal(2))
		})

		It("should keep only cloud_transport and alias_sidewalk for Sidewalk on the record", func() {
			out := decode(claimMac(testMac))

			details := record(out.NodeID)
			Expect(details.CloudTransport()).To(Equal(sidewalktransport.Name))
			Expect(!transport.IsBuiltIn(details.CloudTransport())).To(BeTrue())
			Expect(details.Alias(alias)).NotTo(BeEmpty())
			for _, gone := range []string{"sidewalk", "delivery", "alias", "cap_sw"} {
				Expect(details.GetServiceData(gone)).To(BeNil())
			}
			Expect(iotMock.VerifyThingExists(out.NodeID)).To(BeTrue())
		})

		It("should give another caller claiming the same MAC a node and device of their own", func() {
			first := decode(claimMac(testMac))
			_, otherCtx := test_utils.SetupTestNonAdminUser(ctx, "sidewalk-caller-b", "caller-b@example.com")
			Expect(otherCtx).NotTo(BeNil())

			resp, err := handleRequest(ctx, makeRequest("sidewalk-caller-b", macBody(testMac)))
			Expect(err).To(BeNil())
			theirs := decode(resp)
			Expect(theirs.NodeID).NotTo(Equal(first.NodeID))
			Expect(theirs.WirelessDeviceID).NotTo(Equal(first.WirelessDeviceID))
			Expect(wireless.Devices).To(HaveKey(first.WirelessDeviceID))
		})

		It("should mint different keys for every device", func() {
			first := decode(claimMac(testMac))
			second := decode(claimMac("11:22:33:44:55:66"))

			firstDevice, _ := deviceAndProfile(first.WirelessDeviceID)
			secondDevice, _ := deviceAndProfile(second.WirelessDeviceID)
			Expect(firstDevice.Sidewalk.PrivateKeys).NotTo(Equal(secondDevice.Sidewalk.PrivateKeys))
			firstKey, err := mfg.DevicePublicKey(firstDevice)
			Expect(err).To(BeNil())
			secondKey, err := mfg.DevicePublicKey(secondDevice)
			Expect(err).To(BeNil())
			Expect(secondKey.Equal(firstKey)).To(BeFalse())
		})

		It("should refuse a past-quota claim without minting", func() {
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
				Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 1})).To(Succeed())
			decode(claimMac(testMac))

			resp := claimMac("11:22:33:44:55:66")
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Body).To(ContainSubstring("quota"))
			Expect(wireless.Created).To(HaveLen(1))
		})

		It("should refuse a node on another plugin's transport, before minting", func() {
			DeferCleanup(test_utils.RegisterTransport(sidewalktest.OtherPlugin{}))
			reserve(seededNode)
			details := node_details_db.NewNodeDetailsDB(systemCtx())
			Expect(details.ClaimForCloudTransportAsRead(seededNode, "otherplugin", nil)).To(Succeed())

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Body).To(ContainSubstring(msgOtherPlugin))
			Expect(wireless.Created).To(BeEmpty())
			Expect(transportOf(seededNode)).To(Equal("otherplugin"))
			Expect(aliasSW(seededNode)).To(BeEmpty())
		})

		It("should adopt a Wi-Fi reservation that never registered a node", func() {
			// The id is opaque, so a reservation with no node record is simply the caller's node id.
			reserve(seededNode)

			out := decode(claimMac(testMac))
			Expect(out.NodeID).To(Equal(seededNode))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(transportOf(seededNode)).To(Equal(sidewalktransport.Name))
		})

		It("should answer 500 and mint nothing when the node record cannot be read", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(mock.TableReadFailure{
				DynamoDBClientInterface: original, Table: node_details_db.NodeDetailsTable, Err: errThroughputExceeded,
			})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(BeEmpty())
		})

		It("should reserve nothing and spend no quota when the profile fetch fails", func() {
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
				Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 1})).To(Succeed())
			profile := wireless.Profiles[profileID]
			delete(wireless.Profiles, profileID)

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(wireless.Created).To(BeEmpty())
			Expect(reservation()).To(BeNil())

			wireless.Profiles[profileID] = profile
			Expect(claimMac("11:22:33:44:55:66").StatusCode).To(Equal(http.StatusOK))
		})

		It("should not blame IoT Wireless when Parameter Store fails", func() {
			awscommon.SetSSMClient(failingParameter{SSMClientInterface: awscommon.GetSSMClient(), name: profileParameter})
			Expect(ssmutil.ClearCachedParameter(profileParameter)).To(Succeed())

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Body).To(ContainSubstring(msgUnreadable))
		})

		It("should mint nothing when the node's thing cannot be created", func() {
			iotMock.ForceThingCreationError = true

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(BeEmpty())
			Expect(aliasSW(reservedNode())).To(BeEmpty())
		})

		DescribeTable("should report unavailable without minting when the profile cannot be packed",
			func(breakProfile func(*iotwireless.GetDeviceProfileOutput)) {
				breakProfile(wireless.Profiles[profileID])

				Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusServiceUnavailable))
				Expect(wireless.Created).To(BeEmpty())
			},
			Entry("no application server key", func(profile *iotwireless.GetDeviceProfileOutput) {
				profile.Sidewalk.ApplicationServerPublicKey = nil
			}),
			Entry("an application server key that is not 32 bytes", func(profile *iotwireless.GetDeviceProfileOutput) {
				profile.Sidewalk.ApplicationServerPublicKey = aws.String("00")
			}),
			Entry("a DeviceTypeId that does not end in 4 ASCII characters", func(profile *iotwireless.GetDeviceProfileOutput) {
				profile.Sidewalk.DakCertificateMetadata = []iotwirelesstypes.DakCertificateMetadata{{DeviceTypeId: aws.String("type-éé")}}
			}),
		)

		DescribeTable("should name no device when IoT Wireless refuses the create, so a retry mints",
			func(refusal error, status int) {
				wireless.Errors["CreateWirelessDevice"] = refusal

				Expect(claimMac(testMac).StatusCode).To(Equal(status))
				Expect(aliasSW(reservedNode())).To(BeEmpty())
				Expect(wireless.Created).To(BeEmpty())

				delete(wireless.Errors, "CreateWirelessDevice")
				out := decode(claimMac(testMac))
				Expect(aliasSW(out.NodeID)).To(Equal(out.WirelessDeviceID))
			},
			Entry("a throttle", &iotwirelesstypes.ThrottlingException{Message: aws.String("slow down")}, http.StatusTooManyRequests),
			Entry("a destination that does not exist", &iotwirelesstypes.ResourceNotFoundException{Message: aws.String("no destination")},
				http.StatusServiceUnavailable),
			Entry("a denied create", &iotwirelesstypes.AccessDeniedException{Message: aws.String("denied")}, http.StatusBadGateway),
		)

		It("should keep the device named when its read-back fails, and a retry reuses it", func() {
			wireless.Errors["GetWirelessDevice"] = errors.New("internal failure")

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusBadGateway))
			Expect(wireless.Created).To(HaveLen(1))
			minted := aliasSW(reservedNode())
			Expect(wireless.Devices).To(HaveKey(minted))

			delete(wireless.Errors, "GetWirelessDevice")
			out := decode(claimMac(testMac))
			Expect(out.WirelessDeviceID).To(Equal(minted))
			Expect(wireless.Created).To(HaveLen(1))
		})

		It("should answer 429, as for any throttle, when the read-back is throttled, keeping the device", func() {
			wireless.Errors["GetWirelessDevice"] = &iotwirelesstypes.ThrottlingException{Message: aws.String("slow down")}

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusTooManyRequests))
			Expect(resp.Body).To(ContainSubstring(msgThrottled))
			Expect(wireless.Devices).To(HaveKey(aliasSW(reservedNode())))
		})

		It("should delete a device it cannot name on the record, and a retry mints another", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(recordWriteFailure{original})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(wireless.Devices).To(BeEmpty(), "no record names it, so nothing would reuse it")
			Expect(iotMock.GetCertificatesDirect()).To(BeEmpty())
			nodeID := reservedNode()
			Expect(aliasSW(nodeID)).To(BeEmpty())

			out := decode(claimMac(testMac))
			Expect(out.NodeID).To(Equal(nodeID))
			Expect(aliasSW(nodeID)).To(Equal(out.WirelessDeviceID))
			Expect(wireless.Created).To(HaveLen(2))
		})

		It("should keep a device whose record write landed though its response was lost, and a retry reuses it", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(recordWriteLost{original})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Devices).To(HaveLen(1), "the record names it, so it is not deleted")
			nodeID := reservedNode()
			Expect(wireless.Devices).To(HaveKey(aliasSW(nodeID)))

			out := decode(claimMac(testMac))
			Expect(out.WirelessDeviceID).To(Equal(aliasSW(nodeID)))
			Expect(wireless.Created).To(HaveLen(1), "no signature spent")
		})

		It("should keep the device when the record cannot be read after a failed write", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(&recordUnreadableAfterWriteFailure{DynamoDBClientInterface: original})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Devices).To(HaveLen(1), "kept rather than risk deleting a named device")
			Expect(aliasSW(reservedNode())).To(BeEmpty())
		})

		It("should keep a device it can neither name nor delete", func() {
			wireless.Errors["DeleteWirelessDevice"] = errors.New("internal failure")
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(recordWriteFailure{original})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Devices).To(HaveLen(1))
			Expect(aliasSW(reservedNode())).To(BeEmpty())
		})
	})

	Describe("reuse", func() {
		It("should leave the node record unwritten on a repeat claim, in five reads and one write", func() {
			decode(claimMac(testMac))
			resetProfile()
			decode(claimMac(testMac))

			reads, writes, recordWrites := profiled()
			Expect(reads).To(Equal(5), "the caller, the reservation, the record twice, and the group row")
			Expect(writes).To(Equal(1), "the reservation's CA")
			Expect(recordWrites).To(BeZero())
		})

		It("should reuse the device on every repeat claim, minting nothing", func() {
			first := decode(claimMac(testMac))
			again := decode(claimMac("aa-bb-cc-dd-ee-ff"))

			Expect(sameDevice(again)).To(Equal(sameDevice(first)))
			Expect(wireless.Created).To(HaveLen(1))
		})

		It("should leave a reused device's positioning alone when it already goes to the location destination", func() {
			first := decode(claimMac(testMac))
			Expect(sameDevice(decode(claimMac(testMac)))).To(Equal(sameDevice(first)))
			Expect(wireless.Updated).To(BeEmpty())
		})

		DescribeTable("should turn on positioning for a reused device without it, or pointing elsewhere",
			func(update iotwireless.UpdateWirelessDeviceInput) {
				first := decode(claimMac(testMac))
				update.Id = aws.String(first.WirelessDeviceID)
				_, err := wireless.UpdateWirelessDevice(ctx, &update)
				Expect(err).To(BeNil())
				wireless.Updated = nil

				Expect(sameDevice(decode(claimMac(testMac)))).To(Equal(sameDevice(first)))
				Expect(wireless.Updated).To(HaveLen(1))
				device, err := wireless.GetWirelessDevice(ctx, &iotwireless.GetWirelessDeviceInput{Identifier: aws.String(first.WirelessDeviceID), IdentifierType: iotwirelesstypes.WirelessDeviceIdTypeWirelessDeviceId})
				Expect(err).To(BeNil())
				Expect(device.Positioning).To(Equal(iotwirelesstypes.PositioningConfigStatusEnabled))
				Expect(aws.ToString(device.Sidewalk.Positioning.DestinationName)).To(Equal(locationDest))
			},
			Entry("minted before positioning", iotwireless.UpdateWirelessDeviceInput{Positioning: iotwirelesstypes.PositioningConfigStatusDisabled}),
			Entry("another destination", iotwireless.UpdateWirelessDeviceInput{Positioning: iotwirelesstypes.PositioningConfigStatusEnabled,
				Sidewalk: &iotwirelesstypes.SidewalkUpdateWirelessDevice{Positioning: &iotwirelesstypes.SidewalkPositioning{DestinationName: aws.String("elsewhere")}}}),
		)

		DescribeTable("should fail a reuse whose positioning update fails, so a retry finishes it",
			func(refusal error, status int) {
				first := decode(claimMac(testMac))
				_, err := wireless.UpdateWirelessDevice(ctx, &iotwireless.UpdateWirelessDeviceInput{Id: aws.String(first.WirelessDeviceID), Positioning: iotwirelesstypes.PositioningConfigStatusDisabled})
				Expect(err).To(BeNil())
				wireless.Errors["UpdateWirelessDevice"] = refusal

				Expect(claimMac(testMac).StatusCode).To(Equal(status))

				delete(wireless.Errors, "UpdateWirelessDevice")
				Expect(sameDevice(decode(claimMac(testMac)))).To(Equal(sameDevice(first)))
				Expect(wireless.Created).To(HaveLen(1))
			},
			Entry("a throttle", &iotwirelesstypes.ThrottlingException{Message: aws.String("slow down")}, http.StatusTooManyRequests),
			Entry("a location destination that does not exist", &iotwirelesstypes.ResourceNotFoundException{Message: aws.String("no destination")}, http.StatusServiceUnavailable),
			Entry("a denied update", &iotwirelesstypes.AccessDeniedException{Message: aws.String("denied")}, http.StatusBadGateway),
		)

		It("should mint afresh when AWS no longer has the recorded device", func() {
			first := decode(claimMac(testMac))
			delete(wireless.Devices, first.WirelessDeviceID)

			again := decode(claimMac(testMac))
			Expect(again.NodeID).To(Equal(first.NodeID))
			Expect(again.WirelessDeviceID).NotTo(Equal(first.WirelessDeviceID))
			Expect(aliasSW(again.NodeID)).To(Equal(again.WirelessDeviceID))

			// The new device is the one every later claim reuses.
			Expect(sameDevice(decode(claimMac(testMac)))).To(Equal(sameDevice(again)))
			Expect(wireless.Created).To(HaveLen(2))
		})

		Context("after the deployment moves to another device profile", func() {
			const nextProfile = "00000000-0000-0000-0001-0000000000ff"
			var first claimed

			BeforeEach(func() {
				first = decode(claimMac(testMac))
				Expect(wireless.AddDeviceProfile(nextProfile)).To(Succeed())
				Expect(ssmutil.StoreParameterSecure(ctx, profileParameter, nextProfile)).To(Succeed())
				Expect(ssmutil.ClearCachedParameter(profileParameter)).To(Succeed())
			})

			It("should reuse a device minted against the old profile, packed with that profile, minting nothing", func() {
				again := decode(claimMac(testMac))
				Expect(sameDevice(again)).To(Equal(sameDevice(first)))
				Expect(again.MfgBinaryB64).To(Equal(first.MfgBinaryB64), "packed with the old profile's key and APID")
				Expect(wireless.Created).To(HaveLen(1))
			})

			It("should mint a new device against the new profile", func() {
				Expect(claimMac("AA:BB:CC:DD:EE:01").StatusCode).To(Equal(http.StatusOK))
				Expect(wireless.Created).To(HaveLen(2))
				Expect(aws.ToString(wireless.Created[1].Sidewalk.DeviceProfileId)).To(Equal(nextProfile))
			})

			It("should mint again against the new profile once AWS no longer has the old one", func() {
				delete(wireless.Profiles, profileID)

				again := decode(claimMac(testMac))
				Expect(again.NodeID).To(Equal(first.NodeID))
				Expect(again.WirelessDeviceID).NotTo(Equal(first.WirelessDeviceID))
				Expect(aws.ToString(wireless.Created[1].Sidewalk.DeviceProfileId)).To(Equal(nextProfile))
				Expect(wireless.Created).To(HaveLen(2))
			})

			It("should answer 429, minting nothing, when reading the old profile is throttled", func() {
				wireless.Errors["GetDeviceProfile"] = &iotwirelesstypes.ThrottlingException{Message: aws.String("slow down")}
				Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusTooManyRequests))
				Expect(wireless.Created).To(HaveLen(1))
			})
		})

		It("should answer 429 when IoT Wireless throttles the reuse check, minting nothing", func() {
			first := decode(claimMac(testMac))
			wireless.Errors["GetWirelessDevice"] = &iotwirelesstypes.ThrottlingException{Message: aws.String("slow down")}

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusTooManyRequests))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(aliasSW(first.NodeID)).To(Equal(first.WirelessDeviceID))
		})

		It("should keep a device whose node left its group, and reuse it", func() {
			first := decode(claimMac(testMac))
			Expect(sidewalktest.GroupNode(groupID, first.NodeID, sidewalktransport.Name)).To(Succeed())
			Expect(group_node_db.NewGroupNodeDB(systemCtx()).RemoveNode(groupID, first.NodeID)).To(Succeed())

			Expect(sameDevice(decode(claimMac(testMac)))).To(Equal(sameDevice(first)))
			Expect(wireless.Created).To(HaveLen(1))
		})

		It("should copy a re-minted device to the group row, failing so the claim is retried while the row cannot be written", func() {
			first := decode(claimMac(testMac))
			Expect(sidewalktest.GroupNode(groupID, first.NodeID, sidewalktransport.Name)).To(Succeed())
			delete(wireless.Devices, first.WirelessDeviceID)
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(mock.TableUpdateFailure{DynamoDBClientInterface: original,
				Table: group_node_db.GroupDeviceMappingTable, Err: errThroughputExceeded})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)
			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))

			second := decode(claimMac(testMac))
			Expect(second.WirelessDeviceID).NotTo(Equal(first.WirelessDeviceID))
			row, err := group_node_db.NewGroupNodeDB(systemCtx()).GetGroupNode(groupID, first.NodeID)
			Expect(err).To(BeNil())
			Expect(row.Alias).To(Equal(second.WirelessDeviceID))
		})
	})

	Describe("concurrent claims", func() {
		It("should keep the device recorded first: the later claim deletes its own and answers with the winner's", func() {
			var inner events.APIGatewayProxyResponse
			awscommon.SetIoTWirelessClient(&interleavingWireless{IoTWirelessMock: wireless, before: func() {
				inner = claimMac(testMac)
			}})

			outer := decode(claimMac(testMac))
			winner := decode(inner)
			Expect(sameDevice(outer)).To(Equal(sameDevice(winner)))
			Expect(wireless.Created).To(HaveLen(2))
			Expect(wireless.Devices).To(HaveLen(1))
			Expect(wireless.Devices).To(HaveKey(winner.WirelessDeviceID))
			Expect(aliasSW(outer.NodeID)).To(Equal(winner.WirelessDeviceID))

			// Every claim retires the certificates before it, so the last one answered is the one that works.
			Expect(iotMock.VerifyCertificateActive(outer.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(winner.Certificate)).To(BeFalse())
			Expect(thingCertificates(outer.NodeID)).To(HaveLen(1))
		})

		It("should reuse a device another claim named while this one made the thing, spending no signature", func() {
			var inner claimed
			awscommon.SetIoTClient(&interleavingCreateThing{IoTClientMock: iotMock, after: func() {
				inner = decode(claimMac(testMac))
			}})

			outer := decode(claimMac(testMac))

			Expect(sameDevice(outer)).To(Equal(sameDevice(inner)))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(aliasSW(outer.NodeID)).To(Equal(inner.WirelessDeviceID))
		})

		It("should answer 500, minting nothing, when the record cannot be re-read before the mint", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetIoTClient(&interleavingCreateThing{IoTClientMock: iotMock, after: func() {
				awscommon.SetDynamoDBClient(&getItemFailure{DynamoDBClientInterface: original})
			}})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(BeEmpty())
		})

		It("should still answer when the surplus device cannot be deleted", func() {
			var inner events.APIGatewayProxyResponse
			awscommon.SetIoTWirelessClient(&interleavingWireless{IoTWirelessMock: wireless, before: func() {
				inner = claimMac(testMac)
				wireless.Errors["DeleteWirelessDevice"] = errors.New("internal failure")
			}})

			outer := decode(claimMac(testMac))
			Expect(sameDevice(outer)).To(Equal(sameDevice(decode(inner))))
			Expect(wireless.Devices).To(HaveLen(2))
			Expect(wireless.Created).To(HaveLen(2))
		})
	})

	// wifiCertificate issues an untyped certificate for nodeID over a fresh key, as the Wi-Fi claim does.
	wifiCertificate := func(nodeID string) string {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		ExpectWithOffset(1, err).To(BeNil())
		issuer, _, err := claim.BuildIssuer(ctx)
		ExpectWithOffset(1, err).To(BeNil())
		result, err := issuer.Issue(ctx, &key.PublicKey, certissuer.Profile{CommonName: nodeID})
		ExpectWithOffset(1, err).To(BeNil())
		return result.CertPEM
	}

	// attachWiFiCertificate leaves the node's thing holding an active Wi-Fi certificate, and returns it.
	attachWiFiCertificate := func(nodeID string) string {
		certPEM := wifiCertificate(nodeID)
		arn, err := iotutil.RegisterCertificate(ctx, certPEM)
		ExpectWithOffset(1, err).To(BeNil())
		ExpectWithOffset(1, iotutil.CreateThing(ctx, nodeID)).To(Succeed())
		ExpectWithOffset(1, iotutil.AttachCertificateToThing(ctx, nodeID, arn)).To(Succeed())
		return certPEM
	}

	Describe("a node registered over Wi-Fi", func() {
		var wifiCert string

		// registeredOverWiFi leaves the caller's node as a Wi-Fi claim does: a direct record and a thing holding an active, untyped certificate.
		BeforeEach(func() {
			reserve(seededNode)
			Expect(node_details_db.NewNodeDetailsDB(systemCtx()).AddNode(wifiRecord())).To(Succeed())
			wifiCert = attachWiFiCertificate(seededNode)
		})

		It("should become a Sidewalk node in place, its Wi-Fi certificate retired before the device's is attached", func() {
			out := decode(claimMac(testMac))

			Expect(out.NodeID).To(Equal(seededNode))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeFalse())
			Expect(iotMock.VerifyThingHasCertificate(seededNode, wifiCert)).To(BeFalse())
			Expect(thingCertificates(seededNode)).To(HaveLen(1))
			Expect(iotMock.VerifyThingHasCertificate(seededNode, out.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(out.Certificate)).To(BeTrue())

			details := record(seededNode)
			Expect(details.CloudTransport()).To(Equal(sidewalktransport.Name))
			Expect(details.Alias(alias)).To(Equal(out.WirelessDeviceID))
			Expect(details.RegTs).To(Equal(int64(1)))
		})

		It("should answer 500 before minting or attaching anything when the Wi-Fi certificate cannot be deactivated, and a retry completes it", func() {
			iotMock.ForceUpdateCertificateError = true
			resp := claimMac(testMac)
			iotMock.ForceUpdateCertificateError = false

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(BeEmpty())
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeTrue())
			Expect(thingCertificates(seededNode)).To(HaveLen(1))
			Expect(!transport.IsBuiltIn(record(seededNode).CloudTransport())).To(BeFalse())

			out := decode(claimMac(testMac))
			Expect(out.NodeID).To(Equal(seededNode))
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeFalse())
		})

		It("should refuse a node a register hook typed, such as a bridge, retiring and typing nothing", func() {
			Expect(node_details_db.NewNodeDetailsDB(systemCtx()).SetRolesAndServices(seededNode, []string{"bridge"}, nil)).To(Succeed())

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Body).To(ContainSubstring(msgOtherPlugin))
			Expect(wireless.Created).To(BeEmpty())
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeTrue())
			details := record(seededNode)
			Expect(details.Roles()).To(Equal([]string{"bridge"}))
			Expect(details.Alias(alias)).To(BeEmpty())
		})

		It("should answer 500 and change nothing when the thing's certificates cannot be listed", func() {
			iotMock.ForceListPrincipalsError = true
			resp := claimMac(testMac)
			iotMock.ForceListPrincipalsError = false

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(BeEmpty())
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeTrue())
			Expect(transportOf(seededNode)).NotTo(Equal(sidewalktransport.Name))
		})
	})

	Describe("a thing with no node record", func() {
		var wifiCert string

		// A Wi-Fi registration whose record write failed leaves a working thing and no record.
		BeforeEach(func() {
			reserve(seededNode)
			wifiCert = attachWiFiCertificate(seededNode)
		})

		It("should retire its certificate before minting", func() {
			out := decode(claimMac(testMac))

			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeFalse())
			Expect(iotMock.VerifyThingHasCertificate(seededNode, wifiCert)).To(BeFalse())
			Expect(iotMock.VerifyThingHasCertificate(seededNode, out.Certificate)).To(BeTrue())
			Expect(!transport.IsBuiltIn(record(seededNode).CloudTransport())).To(BeTrue())
		})

		It("should answer 500 with nothing minted or typed when the certificate cannot be deactivated", func() {
			iotMock.ForceUpdateCertificateError = true
			resp := claimMac(testMac)
			iotMock.ForceUpdateCertificateError = false

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(BeEmpty())
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeTrue())
			Expect(record(seededNode)).To(BeNil())
		})

		It("should answer retry, minting nothing, when a Wi-Fi registration lands after its certificates are listed, and a retry retires it", func() {
			var lateCert string
			awscommon.SetIoTClient(&interleavingRetire{IoTClientMock: iotMock, after: func() {
				Expect(node_details_db.NewNodeDetailsDB(systemCtx()).AddNode(wifiRecord())).To(Succeed())
				lateCert = wifiCertificate(seededNode)
				arn, err := iotutil.RegisterCertificate(ctx, lateCert)
				Expect(err).To(BeNil())
				Expect(iotutil.AttachCertificateToThing(ctx, seededNode, arn)).To(Succeed())
			}})

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Body).To(ContainSubstring("The node changed while it was being claimed"))
			Expect(wireless.Created).To(BeEmpty())
			Expect(iotMock.VerifyCertificateActive(lateCert)).To(BeTrue())
			Expect(transportOf(seededNode)).NotTo(Equal(sidewalktransport.Name))

			decode(claimMac(testMac))
			Expect(iotMock.VerifyCertificateActive(lateCert)).To(BeFalse())
		})
	})

	Describe("another writer landing mid-claim", func() {
		It("should answer forbidden, minting nothing, when the node joins another plugin after it was read", func() {
			DeferCleanup(test_utils.RegisterTransport(sidewalktest.OtherPlugin{}))
			reserve(seededNode)
			awscommon.SetIoTClient(&interleavingRetire{IoTClientMock: iotMock, after: func() {
				Expect(node_details_db.NewNodeDetailsDB(systemCtx()).ClaimForCloudTransportAsRead(seededNode, "otherplugin", nil)).To(Succeed())
			}})

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Body).To(ContainSubstring(msgOtherPlugin))
			Expect(wireless.Created).To(BeEmpty())
			Expect(transportOf(seededNode)).To(Equal("otherplugin"))
		})

		It("should answer retry, keeping no surplus device, when another claim names a device AWS no longer has", func() {
			awscommon.SetIoTWirelessClient(&interleavingWireless{IoTWirelessMock: wireless, before: func() {
				_, err := node_details_db.NewNodeDetailsDB(systemCtx()).RecordAlias(reservedNode(), alias, "", "gone-device")
				Expect(err).To(BeNil())
			}})

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Body).To(ContainSubstring(msgRetry))
			Expect(wireless.Devices).To(BeEmpty())

			out := decode(claimMac(testMac))
			Expect(aliasSW(out.NodeID)).To(Equal(out.WirelessDeviceID))
		})
	})

	Describe("a round trip through Wi-Fi", func() {
		It("should keep the device named through a Wi-Fi claim and reuse it on the claim back, minting nothing", func() {
			first := decode(claimMac(testMac))
			wifiCert := wifiCertificate(first.NodeID)
			Expect(node.ReplaceNodeInRmng(systemCtx(), first.NodeID, wifiCert, nil, node.Registration{})).To(Succeed())
			details := record(first.NodeID)
			Expect(!transport.IsBuiltIn(details.CloudTransport())).To(BeFalse())
			Expect(details.Alias(alias)).To(Equal(first.WirelessDeviceID))

			back := decode(claimMac(testMac))
			Expect(sameDevice(back)).To(Equal(sameDevice(first)))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(record(first.NodeID).CloudTransport()).To(Equal(sidewalktransport.Name))
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeFalse())
			Expect(iotMock.VerifyCertificateActive(back.Certificate)).To(BeTrue())
			Expect(thingCertificates(first.NodeID)).To(HaveLen(1))
		})

		It("should answer retry, leaving only the Wi-Fi certificate active, when a Wi-Fi claim moves the node while a repeat claim reuses its device", func() {
			first := decode(claimMac(testMac))
			wifiCert := wifiCertificate(first.NodeID)
			awscommon.SetIoTWirelessClient(&interleavingReuse{IoTWirelessMock: wireless, before: func() {
				Expect(node.ReplaceNodeInRmng(systemCtx(), first.NodeID, wifiCert, nil, node.Registration{})).To(Succeed())
			}})

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Body).To(ContainSubstring(msgRetry))
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeTrue())
			Expect(activeCertificates()).To(Equal(1), "the claim's own certificate is on no thing, so it must not stay active")
			Expect(thingCertificates(first.NodeID)).To(HaveLen(1))
			details := record(first.NodeID)
			Expect(!transport.IsBuiltIn(details.CloudTransport())).To(BeFalse())
			Expect(details.Alias(alias)).To(Equal(first.WirelessDeviceID))
		})

		It("should keep a device minted for a node a Wi-Fi claim moved mid-mint, and the next claim reuses it", func() {
			var wifiCert string
			awscommon.SetIoTWirelessClient(&interleavingWireless{IoTWirelessMock: wireless, before: func() {
				nodeID := reservedNode()
				wifiCert = wifiCertificate(nodeID)
				Expect(node.ReplaceNodeInRmng(systemCtx(), nodeID, wifiCert, nil, node.Registration{})).To(Succeed())
			}})

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			nodeID := reservedNode()
			minted := aliasSW(nodeID)
			Expect(wireless.Devices).To(HaveKey(minted), "the device is named, so it is kept")
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeTrue())
			Expect(!transport.IsBuiltIn(record(nodeID).CloudTransport())).To(BeFalse())

			out := decode(claimMac(testMac))
			Expect(out.WirelessDeviceID).To(Equal(minted))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(iotMock.VerifyCertificateActive(wifiCert)).To(BeFalse())
		})
	})

	Describe("certificate", func() {
		certFrom := func(out claimed) *x509.Certificate {
			cert, err := certissuer.ParseCertificatePEM(out.Certificate)
			ExpectWithOffset(1, err).To(BeNil())
			return cert
		}

		devicePub := func(wirelessDeviceID string) *ecdsa.PublicKey {
			device, _ := deviceAndProfile(wirelessDeviceID)
			pub, err := mfg.DevicePublicKey(device)
			ExpectWithOffset(1, err).To(BeNil())
			return pub
		}

		certID := func(certPEM string) string {
			_, id, ok := iotMock.FindCertificateByPEMDirect(certPEM)
			ExpectWithOffset(1, ok).To(BeTrue(), "certificate not registered")
			return id
		}

		// staleCertificate attaches an active, typed certificate for another key to the node's thing.
		staleCertificate := func(nodeID string) string {
			other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			ExpectWithOffset(1, err).To(BeNil())
			issuer, _, err := claim.BuildIssuer(ctx)
			ExpectWithOffset(1, err).To(BeNil())
			result, err := issuer.Issue(ctx, &other.PublicKey, certissuer.Profile{CommonName: nodeID,
				ExtraNames: []pkix.AttributeTypeAndValue{node.TransportAttribute(sidewalktransport.Name)}})
			ExpectWithOffset(1, err).To(BeNil())
			arn, err := iotutil.RegisterCertificate(ctx, result.CertPEM)
			ExpectWithOffset(1, err).To(BeNil())
			ExpectWithOffset(1, iotutil.AttachCertificateToThing(ctx, nodeID, arn)).To(Succeed())
			return result.CertPEM
		}

		failIssuer := func() {
			claim.BuildIssuer = func(context.Context) (certissuer.Issuer, string, error) {
				return nil, "", errors.New("ParameterNotFound: /rmng/base/claiming-ca-key-arn")
			}
		}

		It("should issue one over the device's key, naming the node and its type, under the claiming CA", func() {
			out := decode(claimMac(testMac))
			cert := certFrom(out)

			Expect(cert.Subject.CommonName).To(Equal(out.NodeID))
			Expect(node.TransportFromCertificate(cert)).To(Equal(sidewalktransport.Name))
			Expect(cert.PublicKey.(*ecdsa.PublicKey).Equal(devicePub(out.WirelessDeviceID))).To(BeTrue())
			Expect(out.CACertificate).To(Equal(caPEM))
			ca, err := certissuer.ParseCertificatePEM(caPEM)
			Expect(err).To(BeNil())
			roots := x509.NewCertPool()
			roots.AddCert(ca)
			_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
			Expect(err).To(BeNil())
		})

		It("should register it active on the node's thing with no IoT policy, and record the issuing CA", func() {
			out := decode(claimMac(testMac))

			Expect(iotMock.VerifyThingHasCertificate(out.NodeID, out.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(out.Certificate)).To(BeTrue())
			cert, ok := iotMock.GetCertificateDirect(certID(out.Certificate))
			Expect(ok).To(BeTrue())
			Expect(iotMock.GetAttachedPolicies(cert.Arn)).To(BeEmpty())

			readCtx := rmngctx.NewRmngContext(user.NewUser("reader"))
			readCtx.SetAllow(utils.NodeAdminGetReservation, normMac)
			reservation, err := node_id_reservation_db.NewNodeIDReservationsDB(readCtx).GetReservation(callerID, normMac)
			Expect(err).To(BeNil())
			Expect(reservation.CAID).To(Equal(caID))
		})

		It("should carry the operator's subject and validity", func() {
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
				Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: claim.DefaultMaxNodesPerClaimant, LeafValidityYears: 2,
				Subject: certissuer.Subject{Organization: "Example Org"}})).To(Succeed())

			cert := certFrom(decode(claimMac(testMac)))
			Expect(cert.Subject.Organization).To(Equal([]string{"Example Org"}))
			Expect(cert.NotAfter).To(BeTemporally("~", time.Now().Add(2*365*24*time.Hour), time.Hour))
		})

		It("should issue a new one on every claim and retire the one before, deactivated and detached, never deleted", func() {
			first := decode(claimMac(testMac))
			again := decode(claimMac(testMac))

			Expect(again.Certificate).NotTo(Equal(first.Certificate))
			Expect(certFrom(again).PublicKey.(*ecdsa.PublicKey).Equal(devicePub(again.WirelessDeviceID))).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(again.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyThingHasCertificate(again.NodeID, again.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateExists(first.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(first.Certificate)).To(BeFalse())
			Expect(iotMock.VerifyThingHasCertificate(first.NodeID, first.Certificate)).To(BeFalse())
			Expect(thingCertificates(again.NodeID)).To(HaveLen(1))
			Expect(wireless.Created).To(HaveLen(1), "no signature spent")
		})

		It("should leave the thing an active certificate when two repeat claims overlap", func() {
			first := decode(claimMac(testMac))
			var inner claimed
			awscommon.SetIoTClient(&interleavingAttach{IoTClientMock: iotMock, after: func() {
				inner = decode(claimMac(testMac))
			}})

			outer := decode(claimMac(testMac))

			Expect(outer.WirelessDeviceID).To(Equal(first.WirelessDeviceID))
			Expect(inner.WirelessDeviceID).To(Equal(first.WirelessDeviceID))
			Expect(iotMock.VerifyCertificateActive(inner.Certificate)).To(BeTrue(), "the claim that listed last keeps its certificate")
			Expect(thingCertificates(first.NodeID)).To(ConsistOf(certID(inner.Certificate)))
			Expect(iotMock.VerifyCertificateActive(outer.Certificate)).To(BeFalse())
			Expect(iotMock.VerifyCertificateActive(first.Certificate)).To(BeFalse())
			Expect(wireless.Created).To(HaveLen(1), "no signature spent")
		})

		It("should retire any other certificate on the thing", func() {
			first := decode(claimMac(testMac))
			stale := staleCertificate(first.NodeID)

			again := decode(claimMac(testMac))
			Expect(iotMock.VerifyCertificateExists(stale)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(stale)).To(BeFalse())
			Expect(iotMock.VerifyThingHasCertificate(again.NodeID, stale)).To(BeFalse())
		})

		It("should answer 500 when another certificate cannot be retired, keeping the device, and a retry retires it", func() {
			first := decode(claimMac(testMac))
			stale := staleCertificate(first.NodeID)
			iotMock.ForceUpdateCertificateError = true
			resp := claimMac(testMac)
			iotMock.ForceUpdateCertificateError = false

			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(resp.Body).NotTo(ContainSubstring("BEGIN CERTIFICATE"))
			Expect(iotMock.VerifyCertificateActive(stale)).To(BeTrue())
			Expect(wireless.Devices).To(HaveKey(first.WirelessDeviceID))

			again := decode(claimMac(testMac))
			Expect(again.WirelessDeviceID).To(Equal(first.WirelessDeviceID))
			Expect(iotMock.VerifyCertificateActive(stale)).To(BeFalse())
			Expect(thingCertificates(again.NodeID)).To(HaveLen(1))
		})

		It("should answer 500 when the thing's certificates cannot be listed, keeping the device", func() {
			first := decode(claimMac(testMac))
			iotMock.ForceListPrincipalsError = true

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Created).To(HaveLen(1))
			Expect(aliasSW(first.NodeID)).To(Equal(first.WirelessDeviceID))
		})

		It("should recreate a missing thing on a reuse and attach the new certificate to it", func() {
			first := decode(claimMac(testMac))
			delete(iotMock.Things, first.NodeID)

			again := decode(claimMac(testMac))
			Expect(wireless.Created).To(HaveLen(1), "no signature spent")
			Expect(iotMock.VerifyThingHasCertificate(again.NodeID, again.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(again.Certificate)).To(BeTrue())
		})

		It("should answer 500 on a reuse when the thing cannot be created, issuing nothing", func() {
			first := decode(claimMac(testMac))
			delete(iotMock.Things, first.NodeID)
			iotMock.ForceThingCreationError = true

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(iotMock.GetCertificatesDirect()).To(HaveLen(1))
			Expect(wireless.Devices).To(HaveKey(first.WirelessDeviceID))
		})

		It("should still answer when the issuing CA cannot be recorded on the reservation", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(mock.TableUpdateFailure{DynamoDBClientInterface: original,
				Table: node_id_reservation_db.NodeIDReservationsTable, Err: errThroughputExceeded})
			resp := claimMac(testMac)
			awscommon.SetDynamoDBClient(original)

			out := decode(resp)
			Expect(iotMock.VerifyCertificateActive(out.Certificate)).To(BeTrue())
			readCtx := rmngctx.NewRmngContext(user.NewUser("reader"))
			readCtx.SetAllow(utils.NodeAdminGetReservation, normMac)
			reservation, err := node_id_reservation_db.NewNodeIDReservationsDB(readCtx).GetReservation(callerID, normMac)
			Expect(err).To(BeNil())
			Expect(reservation.CAID).To(BeEmpty())
		})

		It("should issue for the new key on a re-mint and retire the old certificate", func() {
			first := decode(claimMac(testMac))
			delete(wireless.Devices, first.WirelessDeviceID)

			again := decode(claimMac(testMac))
			Expect(again.WirelessDeviceID).NotTo(Equal(first.WirelessDeviceID))
			Expect(certFrom(again).PublicKey.(*ecdsa.PublicKey).Equal(devicePub(again.WirelessDeviceID))).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(again.Certificate)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(first.Certificate)).To(BeFalse())
		})

		It("should answer 500 before minting or typing the node when the claiming CA was never bootstrapped", func() {
			failIssuer()

			resp := claimMac(testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(resp.Body).To(ContainSubstring(msgIssueFailed))
			Expect(wireless.Created).To(BeEmpty())
			Expect(reservation()).To(BeNil(), "nothing reserved, so no record or thing either")
		})

		It("should answer 500 on a reuse when the claiming CA is gone, leaving the device", func() {
			first := decode(claimMac(testMac))
			failIssuer()

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(wireless.Devices).To(HaveKey(first.WirelessDeviceID))
			Expect(wireless.Created).To(HaveLen(1))
		})

		It("should 404 before minting when the claiming configuration cannot be read, as the Wi-Fi claim does", func() {
			Expect(ssmutil.StoreParameterSecure(ctx, ca_bootstrap.ParamConfig, "not json")).To(Succeed())

			Expect(claimMac(testMac).StatusCode).To(Equal(http.StatusNotFound))
			Expect(wireless.Created).To(BeEmpty())
		})

		DescribeTable("should keep the minted device named and let a retry certify it without minting",
			func(breakIt func(), heal func()) {
				breakIt()
				resp := claimMac(testMac)
				Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
				Expect(resp.Body).NotTo(ContainSubstring("BEGIN CERTIFICATE"))
				Expect(wireless.Created).To(HaveLen(1))
				nodeID := reservedNode()
				minted := aliasSW(nodeID)
				Expect(wireless.Devices).To(HaveKey(minted), "the record names the device, so a retry reuses it")
				Expect(thingCertificates(nodeID)).To(BeEmpty())
				Expect(activeCertificates()).To(BeZero())

				heal()
				out := decode(claimMac(testMac))
				Expect(out.WirelessDeviceID).To(Equal(minted))
				Expect(wireless.Created).To(HaveLen(1))
				Expect(iotMock.VerifyThingHasCertificate(nodeID, out.Certificate)).To(BeTrue())
				Expect(iotMock.VerifyCertificateActive(out.Certificate)).To(BeTrue())
				Expect(thingCertificates(nodeID)).To(HaveLen(1))
			},
			Entry("when signing fails",
				func() { kmsMock.SignError = errors.New("KMSInvalidStateException") },
				func() { kmsMock.SignError = nil }),
			Entry("when registering fails",
				func() { iotMock.ForceCertificateError = true },
				func() { iotMock.ForceCertificateError = false }),
			Entry("when attaching fails",
				func() { iotMock.ForceCertAttachmentError = true },
				func() { iotMock.ForceCertAttachmentError = false }),
		)
	})

	It("should never write the MFG binary or a private key to the log", func() {
		var buf bytes.Buffer
		saved, savedLevel := utils.Rlog, zerolog.GlobalLevel()
		utils.Rlog = utils.RlogType{Logger: zerolog.New(&buf)}
		zerolog.DefaultContextLogger = &utils.Rlog.Logger
		zerolog.SetGlobalLevel(zerolog.TraceLevel)
		DeferCleanup(func() {
			utils.Rlog = saved
			zerolog.DefaultContextLogger = &utils.Rlog.Logger
			zerolog.SetGlobalLevel(savedLevel)
		})

		out := decode(claimMac(testMac))
		decode(claimMac(testMac))
		wireless.Errors["CreateWirelessDevice"] = errors.New("internal failure")
		Expect(claimMac("11:22:33:44:55:66").StatusCode).To(Equal(http.StatusBadGateway))

		device, _ := deviceAndProfile(out.WirelessDeviceID)
		Expect(buf.Len()).To(BeNumerically(">", 0))
		logged := buf.String()
		Expect(logged).NotTo(ContainSubstring(out.MfgBinaryB64))
		for _, key := range device.Sidewalk.PrivateKeys {
			Expect(strings.ToLower(logged)).NotTo(ContainSubstring(aws.ToString(key.Value)))
		}
	})
})

// macRequestOfLength builds a request whose mac_addr is present and hexadecimal but the wrong length, which validation catches rather than the required-field check.
func macRequestOfLength(userID, mac string) events.APIGatewayProxyRequest {
	body, err := json.Marshal(map[string]string{"mac_addr": mac})
	Expect(err).To(BeNil())
	return events.APIGatewayProxyRequest{
		HTTPMethod: http.MethodPost,
		Resource:   claimResource,
		Path:       "/v1/sidewalk/claim",
		Body:       string(body),
		RequestContext: events.APIGatewayProxyRequestContext{
			Identity: events.APIGatewayRequestIdentity{
				CognitoIdentityID:             userID,
				CognitoAuthenticationProvider: test_utils.OIDCAuthProvider(userID),
			},
		},
	}
}

// recordWriteFailure fails the write that names a minted device on the record.
type recordWriteFailure struct {
	awscommon.DynamoDBClientInterface
}

func (f recordWriteFailure) UpdateItem(ctx context.Context, params *dynamodb.UpdateItemInput,
	optFns ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	for _, name := range params.ExpressionAttributeNames {
		if name == alias.Attribute {
			return nil, errThroughputExceeded
		}
	}
	return f.DynamoDBClientInterface.UpdateItem(ctx, params, optFns...)
}

// recordWriteLost applies the alias_sidewalk write and then fails it, as a response lost after DynamoDB committed.
type recordWriteLost struct {
	awscommon.DynamoDBClientInterface
}

func (f recordWriteLost) UpdateItem(ctx context.Context, params *dynamodb.UpdateItemInput,
	optFns ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	out, err := f.DynamoDBClientInterface.UpdateItem(ctx, params, optFns...)
	for _, name := range params.ExpressionAttributeNames {
		if name == alias.Attribute && err == nil {
			return nil, errThroughputExceeded
		}
	}
	return out, err
}

// recordUnreadableAfterWriteFailure fails the alias_sidewalk write and every record read after it.
type recordUnreadableAfterWriteFailure struct {
	awscommon.DynamoDBClientInterface
	failed bool
}

func (f *recordUnreadableAfterWriteFailure) UpdateItem(ctx context.Context, params *dynamodb.UpdateItemInput,
	optFns ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	for _, name := range params.ExpressionAttributeNames {
		if name == alias.Attribute {
			f.failed = true
			return nil, errThroughputExceeded
		}
	}
	return f.DynamoDBClientInterface.UpdateItem(ctx, params, optFns...)
}

func (f *recordUnreadableAfterWriteFailure) GetItem(ctx context.Context, params *dynamodb.GetItemInput,
	optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.failed {
		return nil, errThroughputExceeded
	}
	return f.DynamoDBClientInterface.GetItem(ctx, params, optFns...)
}

// interleavingCreateThing runs after once, just behind the first CreateThing, which a mint makes before it re-reads the record.
type interleavingCreateThing struct {
	*mock.IoTClientMock
	after func()
}

func (c *interleavingCreateThing) CreateThing(ctx context.Context, params *iot.CreateThingInput,
	optFns ...func(*iot.Options)) (*iot.CreateThingOutput, error) {
	out, err := c.IoTClientMock.CreateThing(ctx, params, optFns...)
	if after := c.after; after != nil {
		c.after = nil
		after()
	}
	return out, err
}

// getItemFailure fails every GetItem.
type getItemFailure struct {
	awscommon.DynamoDBClientInterface
}

func (f *getItemFailure) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, errThroughputExceeded
}

// interleavingWireless runs before once, just ahead of the first mint reaching IoT Wireless, the way an app retry lands while the first call is still minting.
type interleavingWireless struct {
	*mock.IoTWirelessMock
	before func()
}

func (w *interleavingWireless) CreateWirelessDevice(ctx context.Context, params *iotwireless.CreateWirelessDeviceInput,
	optFns ...func(*iotwireless.Options)) (*iotwireless.CreateWirelessDeviceOutput, error) {
	if before := w.before; before != nil {
		w.before = nil
		before()
	}
	return w.IoTWirelessMock.CreateWirelessDevice(ctx, params, optFns...)
}

// interleavingReuse runs before once, just ahead of the first device read, the way a Wi-Fi claim of the same node lands while a repeat Sidewalk claim reuses its device.
type interleavingReuse struct {
	*mock.IoTWirelessMock
	before func()
}

func (w *interleavingReuse) GetWirelessDevice(ctx context.Context, params *iotwireless.GetWirelessDeviceInput,
	optFns ...func(*iotwireless.Options)) (*iotwireless.GetWirelessDeviceOutput, error) {
	if before := w.before; before != nil {
		w.before = nil
		before()
	}
	return w.IoTWirelessMock.GetWirelessDevice(ctx, params, optFns...)
}

// interleavingAttach runs after once, just behind the first certificate attach, the way an overlapping repeat claim lands between a claim's attach and its retire.
type interleavingAttach struct {
	*mock.IoTClientMock
	after func()
}

func (c *interleavingAttach) AttachThingPrincipal(ctx context.Context, params *iot.AttachThingPrincipalInput,
	optFns ...func(*iot.Options)) (*iot.AttachThingPrincipalOutput, error) {
	out, err := c.IoTClientMock.AttachThingPrincipal(ctx, params, optFns...)
	if after := c.after; after != nil {
		c.after = nil
		after()
	}
	return out, err
}

// interleavingRetire runs after once, just behind the first certificate listing, the way a Wi-Fi registration lands between a Sidewalk claim's read of the node and its type write.
type interleavingRetire struct {
	*mock.IoTClientMock
	after func()
}

func (c *interleavingRetire) ListThingPrincipals(ctx context.Context, params *iot.ListThingPrincipalsInput,
	optFns ...func(*iot.Options)) (*iot.ListThingPrincipalsOutput, error) {
	out, err := c.IoTClientMock.ListThingPrincipals(ctx, params, optFns...)
	if after := c.after; after != nil {
		c.after = nil
		after()
	}
	return out, err
}

// failingParameter fails the read of one parameter.
type failingParameter struct {
	awscommon.SSMClientInterface
	name string
}

func (f failingParameter) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) == f.name {
		return nil, errors.New("parameter store is unavailable")
	}
	return f.SSMClientInterface.GetParameter(ctx, in, opts...)
}
