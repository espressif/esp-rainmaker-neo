// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package iotutil

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iot"
	"github.com/aws/aws-sdk-go-v2/service/iot/types"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideo"
	kvs_types "github.com/aws/aws-sdk-go-v2/service/kinesisvideo/types"
	"github.com/aws/smithy-go"
)

// RegisterCertificate registers a certificate with AWS IoT Core
func RegisterCertificate(ctx context.Context, certPEM string) (string, error) {
	iotClient := awscommon.GetIoTClient()

	// Register the certificate
	registerInput := &iot.RegisterCertificateWithoutCAInput{
		CertificatePem: aws.String(certPEM),
		Status:         "ACTIVE",
	}

	resp, err := iotClient.RegisterCertificateWithoutCA(ctx, registerInput)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to register certificate")
	}

	rlog.Debug(ctx).Str("certificateId", *resp.CertificateId).Msg("certificate registered successfully")
	return *resp.CertificateArn, nil
}

// CreateThing creates a new thing in AWS IoT Core
func CreateThing(ctx context.Context, thingName string) error {
	return CreateThingWithAttributes(ctx, thingName, nil)
}

// CreateThingWithAttributes creates an IoT Thing with the provided
// attribute payload. Pass a nil/empty map for no attributes (identical
// to CreateThing). Used to create child Things with custom attributes.
func CreateThingWithAttributes(ctx context.Context, thingName string, attributes map[string]string) error {
	iotClient := awscommon.GetIoTClient()

	createThingInput := &iot.CreateThingInput{
		ThingName: aws.String(thingName),
	}
	if len(attributes) > 0 {
		createThingInput.AttributePayload = &types.AttributePayload{
			Attributes: attributes,
		}
	}

	_, err := iotClient.CreateThing(ctx, createThingInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to create thing: thingName: "+thingName)
	}
	rlog.Debug(ctx).Str("thingName", thingName).Msg("thing created successfully")
	return nil
}

// AttachCertificateToThing attaches a certificate to a thing
func AttachCertificateToThing(ctx context.Context, thingName, certArn string) error {
	iotClient := awscommon.GetIoTClient()

	// Attach the certificate to the thing
	attachInput := &iot.AttachThingPrincipalInput{
		ThingName: aws.String(thingName),
		Principal: aws.String(certArn),
	}

	_, err := iotClient.AttachThingPrincipal(ctx, attachInput)
	if err != nil {
		if IsAlreadyExists(err) {
			rlog.Debug(ctx).Str("certArn", certArn).Str("thingName", thingName).Msg("certificate already attached to thing")
			return nil
		}
		return rmerror.NewRMError(err, "failed to attach certificate to thing")
	}

	rlog.Debug(ctx).Str("certArn", certArn).Str("thingName", thingName).Msg("certificate attached to thing successfully")
	return nil
}

// AttachPolicy attaches a named IoT policy to a certificate; one already attached is nil.
func AttachPolicy(ctx context.Context, policyName, certArn string) error {
	iotClient := awscommon.GetIoTClient()

	_, err := iotClient.AttachPolicy(ctx, &iot.AttachPolicyInput{
		PolicyName: aws.String(policyName),
		Target:     aws.String(certArn),
	})
	if err != nil {
		if IsAlreadyExists(err) {
			rlog.Debug(ctx).Str("policyName", policyName).Str("certArn", certArn).Msg("policy already attached to certificate")
			return nil
		}
		return rmerror.NewRMError(err, fmt.Sprintf("failed to attach policy '%s' to certificate: %v", policyName, err))
	}

	rlog.Debug(ctx).Str("policyName", policyName).Str("certArn", certArn).Msg("policy attached to certificate successfully")
	return nil
}

// IsResourceNotFound reports whether err is AWS IoT's ResourceNotFoundException, such as a policy that does not exist.
func IsResourceNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceNotFoundException"
}

// IsAlreadyExists reports whether err is AWS IoT's ResourceAlreadyExistsException, such as a certificate whose first registration's reply was lost.
func IsAlreadyExists(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceAlreadyExistsException"
}

// EnsureCertificate registers certPEM, or finds the ARN it already has when an earlier attempt registered it, and reports whether this call registered it.
func EnsureCertificate(ctx context.Context, certPEM string) (arn string, created bool, err error) {
	arn, err = RegisterCertificate(ctx, certPEM)
	if err == nil {
		return arn, true, nil
	}
	if !IsAlreadyExists(err) {
		return "", false, rmerror.NewRMError(err, "failed to register certificate")
	}
	certID, err := GetCertIDFromPEM(certPEM)
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to compute the registered certificate's id")
	}
	if arn, err = DescribeCertificateARN(ctx, certID); err != nil {
		return "", false, rmerror.NewRMError(err, "failed to find the registered certificate's ARN")
	}
	return arn, false, nil
}

// ListAttachedPolicies returns the names of every IoT policy attached to a principal (cert ARN), across all pages.
func ListAttachedPolicies(ctx context.Context, principalArn string) ([]string, error) {
	paginator := iot.NewListAttachedPoliciesPaginator(awscommon.GetIoTClient(), &iot.ListAttachedPoliciesInput{
		Target: aws.String(principalArn),
	})
	var names []string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, rmerror.NewRMError(err, fmt.Sprintf("failed to list policies attached to %s", principalArn))
		}
		for _, p := range page.Policies {
			if p.PolicyName != nil {
				names = append(names, *p.PolicyName)
			}
		}
	}
	return names, nil
}

// AttachPolicies attaches each named policy to certArn once, skipping repeats. Idempotent, so a retry after a partial attach completes it.
func AttachPolicies(ctx context.Context, certArn string, names []string) error {
	for _, name := range collections.Unique(names) {
		if err := AttachPolicy(ctx, name, certArn); err != nil {
			return err
		}
	}
	return nil
}

// AttachDefaultPolicy attaches the default thing policy to a certificate.
// Per-service additions owned by core are attached on top of the base policy:
//   - "s3"  → rmng-node-file-policy   (S3 file access via IoT Credential Provider)
//   - "kvs" → rmng-node-video-policy  (KVS access via IoT Credential Provider)
//
// Role policies are attached by node.AttachRolePolicies, not here.
func AttachDefaultPolicy(ctx context.Context, certArn string, services []string) error {
	policyName := os.Getenv("DEFAULT_THING_POLICY_NAME")
	if policyName == "" {
		policyName = "rmng-base-node-policy"
		rlog.Warn(ctx).Str("policyName", policyName).Msg("DEFAULT_THING_POLICY_NAME not set, using fallback policy name")
	}

	if err := AttachPolicy(ctx, policyName, certArn); err != nil {
		return err
	}

	// Only attach the device file policy if the s3 service is requested
	if slices.Contains(services, ServiceS3) {
		deviceFilePolicyName := os.Getenv("DEVICE_FILE_POLICY_NAME")
		if deviceFilePolicyName == "" {
			deviceFilePolicyName = "rmng-node-file-policy"
			rlog.Warn(ctx).Str("policyName", deviceFilePolicyName).Msg("DEVICE_FILE_POLICY_NAME not set, using fallback policy name")
		}

		if err := AttachPolicy(ctx, deviceFilePolicyName, certArn); err != nil {
			return err
		}
	}

	// Attach the device video policy for KVS access via IoT Credential Provider
	if slices.Contains(services, ServiceKVS) {
		deviceVideoPolicyName := os.Getenv("DEVICE_VIDEO_POLICY_NAME")
		if deviceVideoPolicyName == "" {
			deviceVideoPolicyName = "rmng-node-video-policy"
			rlog.Warn(ctx).Str("policyName", deviceVideoPolicyName).Msg("DEVICE_VIDEO_POLICY_NAME not set, using fallback policy name")
		}

		if err := AttachPolicy(ctx, deviceVideoPolicyName, certArn); err != nil {
			return err
		}
	}

	return nil
}

// CreateSignalingChannel creates a KVS signaling channel with the given name.
// Returns nil if the channel already exists (idempotent).
func CreateSignalingChannel(ctx context.Context, channelName string) error {
	kvsClient := awscommon.GetKVSClient()

	_, err := kvsClient.CreateSignalingChannel(ctx, &kinesisvideo.CreateSignalingChannelInput{
		ChannelName: aws.String(channelName),
		ChannelType: kvs_types.ChannelTypeSingleMaster,
	})
	if err != nil {
		var resourceInUse *kvs_types.ResourceInUseException
		if errors.As(err, &resourceInUse) {
			rlog.Debug(ctx).Str("channelName", channelName).Msg("signaling channel already exists")
			return nil
		}
		return rmerror.NewRMError(err, fmt.Sprintf("failed to create signaling channel '%s'", channelName))
	}

	return nil
}

// EnsureSignalingChannel creates the node's KVS signaling channel,
// rmng-v1-{nodeID}, when the node registers with the kvs service.
//
// The device video role (rmng-node-video-role) may connect to that channel but
// never create it, so the node layer calls this next to AttachDefaultPolicy on
// every register and certificate replacement (node.RegisterNodeInRmng /
// UpdateNodeInRmng): the video policy never comes without its channel. A no-op
// for nodes without "kvs"; idempotent for an existing channel.
func EnsureSignalingChannel(ctx context.Context, nodeID string, services []string) error {
	if !slices.Contains(services, ServiceKVS) {
		return nil
	}
	return CreateSignalingChannel(ctx, "rmng-v1-"+nodeID)
}

// Services core attaches a per-node policy for at registration.
const (
	ServiceS3  = "s3"
	ServiceKVS = "kvs"
)

// DescribeThingGroup returns metadata for a thing group, or nil if it does not exist.
func DescribeThingGroup(ctx context.Context, groupName string) (*iot.DescribeThingGroupOutput, error) {
	iotClient := awscommon.GetIoTClient()

	out, err := iotClient.DescribeThingGroup(ctx, &iot.DescribeThingGroupInput{
		ThingGroupName: aws.String(groupName),
	})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceNotFoundException" {
			return nil, nil
		}
		return nil, rmerror.NewRMError(err, "failed to describe thing group")
	}
	return out, nil
}

// CreateThingGroup creates a thing group, optionally under a parent group.
func CreateThingGroup(ctx context.Context, groupName string, parentGroupName string) error {
	iotClient := awscommon.GetIoTClient()

	createGroupInput := &iot.CreateThingGroupInput{
		ThingGroupName: aws.String(groupName),
	}
	if parentGroupName != "" {
		createGroupInput.ParentGroupName = aws.String(parentGroupName)
	}

	_, err := iotClient.CreateThingGroup(ctx, createGroupInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to create thing group")
	}

	rlog.Info(ctx).Str("groupName", groupName).Str("parentGroupName", parentGroupName).Msg("thing group created successfully")
	return nil
}

// AddThingToGroup adds a thing to a thing group
func AddThingToGroup(ctx context.Context, thingName, groupName string) error {
	iotClient := awscommon.GetIoTClient()

	// Add the thing to the group
	addToGroupInput := &iot.AddThingToThingGroupInput{
		ThingName:      aws.String(thingName),
		ThingGroupName: aws.String(groupName),
	}

	_, err := iotClient.AddThingToThingGroup(ctx, addToGroupInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to add thing to group")
	}

	rlog.Info(ctx).Str("groupName", groupName).Msg("thing added to group successfully")
	return nil
}

func GetThingCertificates(ctx context.Context, thingName string) ([]*types.CertificateDescription, error) {
	iotClient := awscommon.GetIoTClient()

	// List the principals (certificates) attached to the thing
	listPrincipalsInput := &iot.ListThingPrincipalsInput{
		ThingName: aws.String(thingName),
	}
	principalsOutput, err := iotClient.ListThingPrincipals(ctx, listPrincipalsInput)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to list principals for thing")
	}

	certificates := make([]*types.CertificateDescription, 0)
	// For each principal, get the certificate details
	for _, principal := range principalsOutput.Principals {

		certID, err := ExtractCertIDFromARN(principal)
		if err != nil {
			return nil, rmerror.NewRMError(err, "failed to extract certificate ID from ARN")
		}

		describeCertInput := &iot.DescribeCertificateInput{
			CertificateId: aws.String(certID),
		}
		certOutput, err := iotClient.DescribeCertificate(ctx, describeCertInput)
		if err != nil {
			return nil, rmerror.NewRMError(fmt.Errorf("failed to describe certificate %s: %w", certID, err), "")
		}
		// Only append certificates with Active status
		if certOutput.CertificateDescription.Status == types.CertificateStatusActive {
			certificates = append(certificates, certOutput.CertificateDescription)
		}
	}

	return certificates, nil
}

// GetThingForCertificate returns the thing a certificate is attached to. A node's certificate is attached to its own thing only, so anything other than exactly one is an error.
func GetThingForCertificate(ctx context.Context, certArn string) (string, error) {
	out, err := awscommon.GetIoTClient().ListPrincipalThings(ctx, &iot.ListPrincipalThingsInput{
		Principal:  aws.String(certArn),
		MaxResults: aws.Int32(2),
	})
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to list things for certificate")
	}
	if len(out.Things) != 1 {
		return "", rmerror.NewRMError(fmt.Errorf("certificate %s is attached to %d things, want 1", certArn, len(out.Things)), "")
	}
	return out.Things[0], nil
}

func ExtractCertIDFromARN(arn string) (string, error) {
	parts := strings.Split(arn, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("invalid ARN format")
	}
	return parts[1], nil
}

// GetCertIDFromPEM derives the AWS IoT certificate ID for a PEM-encoded
// certificate without making an API call. AWS IoT defines the cert ID as the
// lowercase hex SHA-256 of the certificate's DER bytes; computing it locally
// lets us recover the cert's identity (and ARN, via DescribeCertificate) when
// RegisterCertificate returns ResourceAlreadyExistsException on retry.
func GetCertIDFromPEM(certPEM string) (string, error) {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return "", rmerror.NewRMError(fmt.Errorf("failed to parse PEM certificate"), "")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to parse PEM certificate")
	}
	hash := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(hash[:]), nil
}

// DescribeCertificate returns the certificate with id certID, or nil when AWS has none.
func DescribeCertificate(ctx context.Context, certID string) (*types.CertificateDescription, error) {
	out, err := awscommon.GetIoTClient().DescribeCertificate(ctx, &iot.DescribeCertificateInput{
		CertificateId: aws.String(certID),
	})
	if err != nil {
		if IsResourceNotFound(err) {
			return nil, nil
		}
		return nil, rmerror.NewRMError(err, "failed to describe certificate")
	}
	return out.CertificateDescription, nil
}

// DescribeCertificateARN returns the canonical ARN for an existing AWS IoT
// certificate. Used by the registration retry path to recover an ARN for a
// cert that was registered by an earlier (partial) attempt.
func DescribeCertificateARN(ctx context.Context, certID string) (string, error) {
	desc, err := DescribeCertificate(ctx, certID)
	if err != nil {
		return "", err
	}
	if desc == nil || desc.CertificateArn == nil {
		return "", rmerror.NewRMError(fmt.Errorf("DescribeCertificate returned no ARN for %s", certID), "")
	}
	return *desc.CertificateArn, nil
}

func updateCertificate(ctx context.Context, certID string, status types.CertificateStatus) error {
	iotClient := awscommon.GetIoTClient()

	updateInput := &iot.UpdateCertificateInput{
		CertificateId: aws.String(certID),
		NewStatus:     status,
	}
	_, err := iotClient.UpdateCertificate(ctx, updateInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to update certificate")
	}
	return nil
}

// DeactivateCertificate stops a certificate from authenticating, leaving it registered and attached as it was.
func DeactivateCertificate(ctx context.Context, certID string) error {
	return updateCertificate(ctx, certID, types.CertificateStatusInactive)
}

// DeleteCertificate deletes a certificate from AWS IoT Core
func DeleteCertificate(ctx context.Context, certID string) error {
	iotClient := awscommon.GetIoTClient()

	err := updateCertificate(ctx, certID, types.CertificateStatusInactive)
	if err != nil {
		return rmerror.NewRMError(err, "failed to deactivate certificate")
	}

	// Then delete the certificate
	deleteInput := &iot.DeleteCertificateInput{
		CertificateId: aws.String(certID),
	}
	_, err = iotClient.DeleteCertificate(ctx, deleteInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to delete certificate")
	}

	rlog.Debug(ctx).Str("certificateId", certID).Msg("certificate deleted successfully")
	return nil
}

// DeleteThing deletes a thing from AWS IoT Core. Idempotent — returns
// nil if the thing does not exist. The node-registration rollback path
// (and other cleanup flows) rely on this being safe to call twice.
func DeleteThing(ctx context.Context, thingName string) error {
	iotClient := awscommon.GetIoTClient()

	deleteInput := &iot.DeleteThingInput{
		ThingName: aws.String(thingName),
	}

	_, err := iotClient.DeleteThing(ctx, deleteInput)
	if err != nil {
		if IsResourceNotFound(err) {
			rlog.Debug(ctx).Str("thingName", thingName).Msg("thing already absent; delete is a no-op")
			return nil
		}
		return rmerror.NewRMError(err, "failed to delete thing")
	}

	rlog.Debug(ctx).Str("thingName", thingName).Msg("thing deleted successfully")
	return nil
}

// UpdateThingAttribute sets a single attribute on an IoT thing.
// Pass an empty string as attributeValue to effectively clear the attribute.
// This is a best-effort operation; callers should log but not propagate errors.
func UpdateThingAttribute(ctx context.Context, thingName, attributeKey, attributeValue string) error {
	iotClient := awscommon.GetIoTClient()

	updateInput := &iot.UpdateThingInput{
		ThingName: aws.String(thingName),
		AttributePayload: &types.AttributePayload{
			Attributes: map[string]string{
				attributeKey: attributeValue,
			},
			Merge: true,
		},
	}

	_, err := iotClient.UpdateThing(ctx, updateInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to update thing attribute")
	}

	rlog.Debug(ctx).Str("thingName", thingName).Str("key", attributeKey).Msg("thing attribute updated")
	return nil
}

// DeactivateAttachedCertsExcept deactivates, then detaches, every certificate on thingName but keepCertID; a missing thing has none.
func DeactivateAttachedCertsExcept(ctx context.Context, thingName, keepCertID string) error {
	certARNs, err := GetThingCertificateArns(ctx, thingName)
	if err != nil {
		return err
	}
	return DeactivateListedCertsExcept(ctx, thingName, certARNs, keepCertID)
}

// GetThingCertificateArns lists the certificates attached to thingName; a missing thing has none.
func GetThingCertificateArns(ctx context.Context, thingName string) ([]string, error) {
	paginator := iot.NewListThingPrincipalsPaginator(awscommon.GetIoTClient(), &iot.ListThingPrincipalsInput{
		ThingName: aws.String(thingName),
	})
	var certARNs []string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			if IsResourceNotFound(err) {
				return nil, nil
			}
			return nil, rmerror.NewRMError(err, "failed to list principals for thing")
		}
		for _, principal := range page.Principals {
			if strings.Contains(principal, ":cert/") {
				certARNs = append(certARNs, principal)
			}
		}
	}
	return certARNs, nil
}

// DeactivateListedCertsExcept deactivates, then detaches from thingName, each of certARNs but keepCertID. All are deactivated before any is detached, so a failure leaves each one listed for a retry.
func DeactivateListedCertsExcept(ctx context.Context, thingName string, certARNs []string, keepCertID string) error {
	deactivate := make([]string, 0, len(certARNs))
	for _, arn := range certARNs {
		if keepCertID == "" || !strings.HasSuffix(arn, "/"+keepCertID) {
			deactivate = append(deactivate, arn)
		}
	}
	for _, arn := range deactivate {
		certID, err := ExtractCertIDFromARN(arn)
		if err != nil {
			return rmerror.NewRMError(err, "failed to extract certificate ID from ARN")
		}
		if err := updateCertificate(ctx, certID, types.CertificateStatusInactive); err != nil {
			return rmerror.NewRMError(err, fmt.Sprintf("failed to deactivate certificate %s", certID))
		}
	}
	for _, arn := range deactivate {
		if err := DetachThingPrincipal(ctx, thingName, arn); err != nil {
			return err
		}
	}
	return nil
}

// DetachThingPrincipal detaches a certificate from a thing
func DetachThingPrincipal(ctx context.Context, thingName, principal string) error {
	iotClient := awscommon.GetIoTClient()

	detachInput := &iot.DetachThingPrincipalInput{
		ThingName: aws.String(thingName),
		Principal: aws.String(principal),
	}

	_, err := iotClient.DetachThingPrincipal(ctx, detachInput)
	if err != nil {
		return rmerror.NewRMError(err, "failed to detach principal from thing")
	}

	rlog.Debug(ctx).Str("principal", principal).Msg("principal detached from thing successfully")
	return nil
}

// BasicIngestTopic skips the broker and its charge, and the rule's topic() still reads topic: ("r", "a/b") -> "$aws/rules/r/a/b". https://docs.aws.amazon.com/iot/latest/developerguide/iot-basic-ingest.html
func BasicIngestTopic(rule, topic string) string {
	return "$aws/rules/" + rule + "/" + topic
}
