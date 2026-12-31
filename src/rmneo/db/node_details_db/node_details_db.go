// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_details_db

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

const (
	NodeDetailsTable = "rmng-nodes"

	// Key column names
	nodeDetailsHashKey = "node_id"

	// Columns
	nodeDetailsColAdminID        = "admin_id"
	nodeDetailsColRegTs          = "reg_ts"
	nodeDetailsColCloudTransport = "cloud_transport"
	nodeDetailsColRoles          = "roles"
	nodeDetailsColServices       = "services"

	// Legacy handling: main's column for roles, read as a fallback and removed on the next write of the roles.
	legacyColNodeType = "node_type"
	// Legacy handling: main's column for roles and services, read as a fallback and removed on the next write of the roles.
	legacyColRegCapabilities = "reg_capabilities"
)

type NodeDetails struct {
	NodeID  string `dynamodbav:"node_id"`
	AdminID string `dynamodbav:"admin_id,omitempty"`
	RegTs   int64  `dynamodbav:"reg_ts,omitempty"` //seconds

	// Unexported so a caller reads them through the accessors, which answer for a node with no record too.
	cloudTransport string
	roles          []string
	services       []string

	// columns holds the service and alias columns, whose names are known only at runtime.
	columns map[string]types.AttributeValue
}

// NewNodeDetails is the record AddNode creates; an empty cloudTransport leaves the column out, as a record from before it.
func NewNodeDetails(nodeID, cloudTransport string, roles, services []string) NodeDetails {
	return NodeDetails{NodeID: nodeID, cloudTransport: cloudTransport, roles: roles, services: services}
}

// fixedColumns are the names the struct's own fields read, so every other attribute is a runtime-named column.
var fixedColumns = []string{nodeDetailsHashKey, nodeDetailsColAdminID, nodeDetailsColRegTs, nodeDetailsColCloudTransport, nodeDetailsColRoles, nodeDetailsColServices, legacyColNodeType, legacyColRegCapabilities}

// UnmarshalDynamoDBAttributeValue fills the new names on a record written before them, so every read holds one shape: {node_type: "bridge", reg_capabilities: ["s3", "controller"]} -> roles ["bridge", "controller"], services ["s3"], cloud transport "mqtt".
func (nd *NodeDetails) UnmarshalDynamoDBAttributeValue(av types.AttributeValue) error {
	m, ok := av.(*types.AttributeValueMemberM)
	if !ok {
		return rmerror.NewRMError(nil, fmt.Sprintf("node details: want a map attribute, got %T", av))
	}
	type plainNodeDetails NodeDetails
	var plain plainNodeDetails
	if err := attributevalue.Unmarshal(av, &plain); err != nil {
		return err
	}
	*nd = NodeDetails(plain)
	attrs := m.Value
	nd.cloudTransport = ddbu.StringAttr(attrs, nodeDetailsColCloudTransport)
	if nd.cloudTransport == "" {
		nd.cloudTransport = transport.TransportMQTT
	}
	// Legacy handling: a record main wrote has node_type and reg_capabilities instead of roles and services.
	legacyServices, legacyRoles := LegacySplitCapabilities(ddbu.StringListAttr(attrs, legacyColRegCapabilities))
	nd.roles = ddbu.StringListAttr(attrs, nodeDetailsColRoles)
	if _, ok := attrs[nodeDetailsColRoles]; !ok {
		if nodeType := ddbu.StringAttr(attrs, legacyColNodeType); nodeType != "" {
			legacyRoles = append([]string{nodeType}, legacyRoles...)
		}
		nd.roles = collections.Unique(legacyRoles)
	}
	nd.services = ddbu.StringListAttr(attrs, nodeDetailsColServices)
	if _, ok := attrs[nodeDetailsColServices]; !ok {
		nd.services = legacyServices
	}
	for name, value := range attrs {
		if slices.Contains(fixedColumns, name) {
			continue
		}
		if nd.columns == nil {
			nd.columns = make(map[string]types.AttributeValue)
		}
		nd.columns[name] = value
	}
	return nil
}

// MarshalDynamoDBAttributeValue writes only the new names, an empty one left out, alongside the runtime-named columns.
func (nd NodeDetails) MarshalDynamoDBAttributeValue() (types.AttributeValue, error) {
	type plainNodeDetails NodeDetails
	attrs, err := attributevalue.MarshalMap(plainNodeDetails(nd))
	if err != nil {
		return nil, err
	}
	maps.Copy(attrs, nd.columns)
	if nd.cloudTransport != "" {
		attrs[nodeDetailsColCloudTransport] = &types.AttributeValueMemberS{Value: nd.cloudTransport}
	}
	for column, values := range map[string][]string{nodeDetailsColRoles: nd.roles, nodeDetailsColServices: nd.services} {
		if len(values) == 0 {
			continue
		}
		if attrs[column], err = attributevalue.Marshal(values); err != nil {
			return nil, err
		}
	}
	return &types.AttributeValueMemberM{Value: attrs}, nil
}

type NodeDetailsDB struct {
	Ctx     *rmngctx.RmngContext
	records *ddbu.Table[NodeDetails]
}

func NewNodeDetailsDB(ctx *rmngctx.RmngContext) *NodeDetailsDB {
	schema := ddbu.Schema{Name: NodeDetailsTable, HashKey: nodeDetailsHashKey}
	return &NodeDetailsDB{
		Ctx:     ctx,
		records: ddbu.NewTable[NodeDetails](awscommon.GetDynamoDBClient(), schema),
	}
}

// Alias is the plugin's own id for the device on this record: a record holding alias_sidewalk "wd-123" -> "wd-123"; empty when it names none or nd is nil.
func (nd *NodeDetails) Alias(alias transport.Alias) string {
	if nd == nil {
		return ""
	}
	return ddbu.StringAttr(nd.columns, alias.Attribute)
}

// RecordAlias names id as the plugin's own on the node's record, which must exist, in place of previous ("" for none) and returns the id the record names afterwards. The first recorded wins: ("n1", alias, "", "d2") on a record already naming "d1" writes nothing and returns "d1".
func (db *NodeDetailsDB) RecordAlias(nodeID string, alias transport.Alias, previous, id string) (string, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeUpdate, nodeID); err != nil {
		return "", err
	}
	cond := expression.Name(alias.Attribute).AttributeNotExists()
	if previous != "" {
		cond = cond.Or(expression.Name(alias.Attribute).Equal(expression.Value(previous)))
	}
	update := expression.Set(expression.Name(alias.Attribute), expression.Value(id))
	// Update, never Upsert: a plugin names its device on a record the claim or confirm typed, and creates none.
	_, err := db.records.Update(db.Ctx.Context, db.records.Key(nodeID), update, ddbu.WriteOpts{If: cond, ReturnOld: true})
	if err == nil {
		return id, nil
	}
	if !ddbu.IsConditionFailed(err) {
		return "", rmerror.NewRMError(err, "failed to record the plugin's id on the node")
	}
	// The condition fails on a record naming another id, which ALL_OLD carries, or on no record at all.
	old, _ := ddbu.OldItem[NodeDetails](err)
	winner := old.Alias(alias)
	if winner == "" {
		return "", rmerror.NewRMError(err, "the node has no record to name the plugin's id on")
	}
	return winner, nil
}

// ClearAlias removes the plugin's own id from the node's record when it still names id, for a plugin whose removal invalidates the id. Idempotent: a record naming another id, or none, is left alone.
func (db *NodeDetailsDB) ClearAlias(nodeID string, alias transport.Alias, id string) error {
	if err := db.Ctx.IsAuthorized(utils.NodeUpdate, nodeID); err != nil {
		return err
	}
	update := expression.Remove(expression.Name(alias.Attribute))
	cond := expression.Name(alias.Attribute).Equal(expression.Value(id))
	if _, err := db.records.Update(db.Ctx.Context, db.records.Key(nodeID), update, ddbu.WriteOpts{If: cond}); err != nil && !ddbu.IsConditionFailed(err) {
		return rmerror.NewRMError(err, "failed to clear the plugin's id on the node")
	}
	return nil
}

// GetNodeDetails retrieves the complete row from node_details table
func (db *NodeDetailsDB) GetNodeDetails(nodeID string) (*NodeDetails, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeGet, nodeID); err != nil {
		return nil, err
	}

	details, found, err := db.records.Get(db.Ctx.Context, db.records.Key(nodeID), ddbu.ReadOpts{})
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get node details")
	}
	if !found {
		return nil, nil
	}
	return &details, nil
}

// transportAndRolesColumns include main's column names (legacy handling), so a record not yet rewritten still reads its roles and services.
var transportAndRolesColumns = []string{nodeDetailsColCloudTransport, nodeDetailsColRoles, nodeDetailsColServices, legacyColNodeType, legacyColRegCapabilities}

// getTransportAndRoles is nil for an absent row, which the accessors read as a record with none.
func (db *NodeDetailsDB) getTransportAndRoles(nodeID string) (*NodeDetails, error) {
	details, found, err := db.records.Get(db.Ctx.Context, db.records.Key(nodeID), ddbu.ReadOpts{Project: transportAndRolesColumns})
	if err != nil || !found {
		return nil, err
	}
	return &details, nil
}

// GetRoles returns the node's roles; an absent row or unset field yields none.
func (db *NodeDetailsDB) GetRoles(nodeID string) ([]string, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeGet, nodeID); err != nil {
		return nil, err
	}
	details, err := db.getTransportAndRoles(nodeID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get node roles")
	}
	return details.Roles(), nil
}

// RolesOf reads the roles of every node in nodeIDs the caller may read, in one batch; a node without a record has none, and one the caller may not read is left out.
func (db *NodeDetailsDB) RolesOf(nodeIDs []string) (map[string][]string, error) {
	keys := make([]ddbu.Key, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		if db.Ctx.IsAuthorized(utils.NodeGet, id) == nil {
			keys = append(keys, db.records.Key(id))
		}
	}
	roles := make(map[string][]string, len(keys))
	if len(keys) == 0 {
		return roles, nil
	}
	records, err := db.records.BatchGet(db.Ctx.Context, keys, ddbu.ReadOpts{Project: append([]string{nodeDetailsHashKey}, transportAndRolesColumns...)})
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read node roles")
	}
	for _, details := range records {
		if nodeRoles := details.Roles(); len(nodeRoles) > 0 {
			roles[details.NodeID] = nodeRoles
		}
	}
	return roles, nil
}

func (db *NodeDetailsDB) AddNode(details NodeDetails) error {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminAdd, details.NodeID); err != nil {
		return err
	}

	return db.records.Create(db.Ctx.Context, details)
}

// SetCloudTransportMatterBridge records a pure Matter node, creating the record if needed, and leaves a record with another cloud transport alone so a RainMaker device joining the fabric keeps its own session.
func (db *NodeDetailsDB) SetCloudTransportMatterBridge(nodeID string) error {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminAdd, nodeID); err != nil {
		return err
	}
	update := setCloudTransport(expression.UpdateBuilder{}, transport.TransportMatterBridge)
	cond := cloudTransportAbsent().Or(sameCloudTransport(transport.TransportMatterBridge))
	if _, err := db.records.Upsert(db.Ctx.Context, db.records.Key(nodeID), update, ddbu.WriteOpts{If: cond}); err != nil && !ddbu.IsConditionFailed(err) {
		return rmerror.NewRMError(err, "failed to record the node's cloud transport")
	}
	return nil
}

var (
	// ErrOwnedByOtherCloudTransport means the node is on another plugin's transport or holds a role, so this claim may not take it.
	ErrOwnedByOtherCloudTransport = errors.New("node belongs to another transport or holds a role")
	// ErrNodeChanged means the record changed between the caller's read and its write, so the caller reads again.
	ErrNodeChanged = errors.New("node changed since it was read")
)

func setCloudTransport(update expression.UpdateBuilder, name string) expression.UpdateBuilder {
	return update.Set(expression.Name(nodeDetailsColCloudTransport), expression.Value(name))
}

// setRolesAndServices writes both lists under their new names, an empty one removed rather than stored, and drops the old columns they replace.
func setRolesAndServices(update expression.UpdateBuilder, roles, services []string) expression.UpdateBuilder {
	update = setOrRemoveList(update, nodeDetailsColRoles, roles)
	update = setOrRemoveList(update, nodeDetailsColServices, services)
	// Legacy handling: drop main's columns now that the new ones are written.
	return update.Remove(expression.Name(legacyColNodeType)).Remove(expression.Name(legacyColRegCapabilities))
}

func setOrRemoveList(update expression.UpdateBuilder, column string, values []string) expression.UpdateBuilder {
	if len(values) == 0 {
		return update.Remove(expression.Name(column))
	}
	return update.Set(expression.Name(column), expression.Value(values))
}

func cloudTransportAbsent() expression.ConditionBuilder {
	return expression.Name(nodeDetailsColCloudTransport).AttributeNotExists()
}

func sameCloudTransport(name string) expression.ConditionBuilder {
	return expression.Name(nodeDetailsColCloudTransport).Equal(expression.Value(name))
}

// noRole reads both names (legacy handling), so an empty node_type on a record main wrote still counts as no role.
func noRole() expression.ConditionBuilder {
	noRoles := expression.Name(nodeDetailsColRoles).AttributeNotExists().Or(expression.Size(expression.Name(nodeDetailsColRoles)).Equal(expression.Value(0)))
	noNodeType := expression.Name(legacyColNodeType).AttributeNotExists().Or(expression.Name(legacyColNodeType).Equal(expression.Value("")))
	return noRoles.And(noNodeType)
}

// unowned is a node on no plugin transport and holding no role: on its own session, or a pure Matter node (none).
func unowned() expression.ConditionBuilder {
	return notOnPlugin().And(noRole())
}

// notOnPlugin is a node of a built-in transport. The condition names only core's closed set, so it needs no registry read and holds whatever plugins are deployed.
func notOnPlugin() expression.ConditionBuilder {
	return cloudTransportAbsent().Or(sameCloudTransport(transport.TransportMQTT), sameCloudTransport(transport.TransportMatterBridge))
}

// SetRolesAndServices overwrites the roles and services on an existing row; it never creates one. A plugin node is refused: only a claim changes a node's transport.
func (db *NodeDetailsDB) SetRolesAndServices(nodeID string, roles, services []string) error {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminAdd, nodeID); err != nil {
		return err
	}
	// An absent cloud_transport reads as mqtt, so writing it only when absent gives a record from before the column its name without changing what it means.
	update := setRolesAndServices(expression.UpdateBuilder{}, roles, services).
		Set(expression.Name(nodeDetailsColCloudTransport), expression.IfNotExists(expression.Name(nodeDetailsColCloudTransport), expression.Value(transport.TransportMQTT)))
	if _, err := db.records.Update(db.Ctx.Context, db.records.Key(nodeID), update, ddbu.WriteOpts{If: notOnPlugin()}); err != nil {
		if ddbu.IsConditionFailed(err) {
			if current := db.currentTransportAndRoles(nodeID); current != nil && !transport.IsBuiltIn(current.CloudTransport()) {
				return ErrOwnedByOtherCloudTransport
			}
		}
		return rmerror.NewRMError(err, "failed to set node roles")
	}
	return nil
}

// ClaimForCloudTransportAsRead moves nodeID onto a plugin transport. read is the record the caller decided on: with one, the node must still be unowned; with nil, there must still be no record or only a pure Matter one. ErrOwnedByOtherCloudTransport for another plugin's node or one with a role, ErrNodeChanged otherwise.
func (db *NodeDetailsDB) ClaimForCloudTransportAsRead(nodeID, transportName string, read *NodeDetails) error {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminAdd, nodeID); err != nil {
		return err
	}
	if transportName == "" || transport.IsBuiltIn(transportName) {
		return rmerror.NewRMError(fmt.Errorf("transport %q is not a plugin's", transportName), "invalid transport")
	}
	// noRole cannot see a role an old record holds only in reg_capabilities, so the record read decides that one.
	if read != nil && read.CloudTransport() != transportName && len(read.Roles()) > 0 {
		return ErrOwnedByOtherCloudTransport
	}
	cond := sameCloudTransport(transportName)
	switch {
	case read == nil:
		cond = cond.Or(expression.Name(nodeDetailsHashKey).AttributeNotExists(), sameCloudTransport(transport.TransportMatterBridge))
	case read.CloudTransport() != transportName:
		cond = cond.Or(unowned())
	}
	update := setCloudTransport(expression.UpdateBuilder{}, transportName).
		Set(expression.Name(nodeDetailsColRegTs), expression.IfNotExists(expression.Name(nodeDetailsColRegTs), expression.Value(time.Now().Unix())))
	_, err := db.records.Upsert(db.Ctx.Context, db.records.Key(nodeID), update, ddbu.WriteOpts{If: cond})
	if err == nil {
		return nil
	}
	if !ddbu.IsConditionFailed(err) {
		return rmerror.NewRMError(err, "failed to record the node's cloud transport")
	}
	current := db.currentTransportAndRoles(nodeID)
	if current == nil {
		return ErrNodeChanged
	}
	if cloudTransport := current.CloudTransport(); cloudTransport != transportName && !transport.IsBuiltIn(cloudTransport) || len(current.Roles()) > 0 {
		return ErrOwnedByOtherCloudTransport
	}
	return ErrNodeChanged
}

// ClaimDirectNode moves fromTransport's node onto its own session, changing only the cloud transport, roles and services so the plugin's own data survives a trip through Wi-Fi.
func (db *NodeDetailsDB) ClaimDirectNode(nodeID, fromTransport string, roles, services []string) error {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminAdd, nodeID); err != nil {
		return err
	}
	if fromTransport == "" || transport.IsBuiltIn(fromTransport) {
		return rmerror.NewRMError(fmt.Errorf("transport %q is not a plugin's", fromTransport), "invalid transport")
	}
	update := setRolesAndServices(setCloudTransport(expression.UpdateBuilder{}, transport.TransportMQTT), roles, services)
	if _, err := db.records.Update(db.Ctx.Context, db.records.Key(nodeID), update, ddbu.WriteOpts{If: sameCloudTransport(fromTransport)}); err != nil {
		if ddbu.IsConditionFailed(err) {
			return ErrNodeChanged
		}
		return rmerror.NewRMError(err, "failed to move the node onto mqtt")
	}
	return nil
}

// currentTransportAndRoles explains a write the condition just refused; nil when the record cannot be read.
func (db *NodeDetailsDB) currentTransportAndRoles(nodeID string) *NodeDetails {
	details, err := db.getTransportAndRoles(nodeID)
	if err != nil {
		return nil
	}
	return details
}

// GetServiceData retrieves data for a specific service
func (db *NodeDetailsDB) GetServiceData(nodeID string, serviceName string) (interface{}, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeGet, nodeID); err != nil {
		return nil, err
	}

	nodeDetails, err := db.GetNodeDetails(nodeID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get service data")
	}
	if nodeDetails == nil {
		return nil, nil // Service data not found
	}

	return nodeDetails.GetServiceData(serviceName)
}

// extractAndMarshalServiceData extracts service data from a potentially nested structure and marshals it for DynamoDB storage
func (db *NodeDetailsDB) extractAndMarshalServiceData(data interface{}, serviceName string) (types.AttributeValue, error) {
	// Service data is always stored in its own column
	var actualData interface{}
	if dataMap, ok := data.(map[string]interface{}); ok {
		if serviceData, exists := dataMap[serviceName]; exists {
			actualData = serviceData
		} else {
			actualData = data
		}
	} else {
		actualData = data
	}

	dataAttr, err := attributevalue.Marshal(actualData)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to marshal service data")
	}

	return dataAttr, nil
}

// UpdateServiceData writes a service field on the accessor's own node row (db.Ctx.GetID()).
func (db *NodeDetailsDB) UpdateServiceData(serviceName string, data interface{}) error {
	nodeID := db.Ctx.GetID()
	if err := db.Ctx.IsAuthorized(utils.NodePutConfig, nodeID); err != nil {
		return err
	}
	_, err := db.setServiceData(nodeID, serviceName, data)
	return err
}

// SetServiceDataForNode writes a service field on the node's record and returns the record as it was before the write.
func (db *NodeDetailsDB) SetServiceDataForNode(nodeID string, serviceName string, data interface{}) (*NodeDetails, error) {
	if err := db.Ctx.IsAuthorized(utils.NodePutConfig, nodeID); err != nil {
		return nil, err
	}
	prior, err := db.setServiceData(nodeID, serviceName, data, ddbu.WriteOpts{ReturnOld: true})
	if err != nil {
		return nil, err
	}
	return &prior, nil
}

func (db *NodeDetailsDB) setServiceData(nodeID string, serviceName string, data interface{}, opts ...ddbu.WriteOpts) (NodeDetails, error) {
	dataAttr, err := db.extractAndMarshalServiceData(data, serviceName)
	if err != nil {
		return NodeDetails{}, err
	}

	// Upsert: an absent row is created, which is required for pure Matter nodes.
	//TODO: a node with no prior row is implicitly created here when service data is written (e.g. by an optional module) rather than at user-node association. Fix by calling AddNode() at assoc time.
	update := expression.Set(expression.Name(serviceName), expression.Value(dataAttr))
	prior, err := db.records.Upsert(db.Ctx.Context, db.records.Key(nodeID), update, opts...)
	if err != nil {
		return NodeDetails{}, rmerror.NewRMError(err, "failed to update service data")
	}
	return prior, nil
}

// DeleteServiceData removes a specific service field from the node configuration
func (db *NodeDetailsDB) DeleteServiceData(nodeID string, serviceName string) error {
	if err := db.Ctx.IsAuthorized(utils.NodeDeleteConfig, nodeID); err != nil {
		return err
	}

	update := expression.Remove(expression.Name(serviceName))
	if _, err := db.records.Upsert(db.Ctx.Context, db.records.Key(nodeID), update); err != nil {
		return rmerror.NewRMError(err, "failed to delete service data")
	}
	return nil
}

// UpdateServiceDataWithVersion writes a service's data and its version in one write and returns the record as written, so the caller sends the device what was stored without reading it back.
func (db *NodeDetailsDB) UpdateServiceDataWithVersion(nodeID string, serviceName string, data interface{}) (*NodeDetails, error) {
	if err := db.Ctx.IsAuthorized(utils.NodePutConfig, nodeID); err != nil {
		return nil, err
	}

	currentTime := time.Now().Unix()

	dataAttr, err := db.extractAndMarshalServiceData(data, serviceName)
	if err != nil {
		return nil, err
	}

	update := expression.Set(expression.Name(serviceName), expression.Value(dataAttr)).
		Set(expression.Name(serviceName+"Ver"), expression.Value(currentTime))
	written, err := db.records.Upsert(db.Ctx.Context, db.records.Key(nodeID), update)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to update service data")
	}
	return &written, nil
}

// DeleteServiceDataWithVersion removes a service's data and bumps its version in one write and returns the record as written, so the caller sends the device what was stored without reading it back.
func (db *NodeDetailsDB) DeleteServiceDataWithVersion(nodeID string, serviceName string) (*NodeDetails, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeDeleteConfig, nodeID); err != nil {
		return nil, err
	}

	update := expression.Remove(expression.Name(serviceName)).
		Set(expression.Name(serviceName+"Ver"), expression.Value(time.Now().Unix()))
	written, err := db.records.Upsert(db.Ctx.Context, db.records.Key(nodeID), update)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to delete service data")
	}
	return &written, nil
}

// CloudTransport is how the cloud reaches the node (docs/en/specs/node_params_messaging.md#transports): mqtt at registration, matter_bridge for a pure Matter node, a plugin's name for one of its nodes; no record at all reads as mqtt.
func (nd *NodeDetails) CloudTransport() string {
	if nd == nil {
		return transport.TransportMQTT
	}
	return nd.cloudTransport
}

// Roles are what the node does besides being a device.
func (nd *NodeDetails) Roles() []string {
	if nd == nil {
		return nil
	}
	return nd.roles
}

// Services are the per-node AWS services whose policies core attached to the certificate.
func (nd *NodeDetails) Services() []string {
	if nd == nil {
		return nil
	}
	return nd.services
}

// GetServiceData retrieves data for a specific service from NodeDetails
func (nd *NodeDetails) GetServiceData(serviceName string) (interface{}, error) {
	if nd == nil {
		return nil, nil
	}

	if dataAttr, ok := nd.columns[serviceName]; ok {
		var data interface{}
		err := attributevalue.Unmarshal(dataAttr, &data)
		if err != nil {
			return nil, rmerror.NewRMError(err, "failed to unmarshal service data")
		}
		return data, nil
	}

	return nil, nil
}

// GetServiceVersion gets the version for a service from NodeDetails
func (nd *NodeDetails) GetServiceVersion(serviceName string) (*int64, error) {
	if nd == nil {
		return nil, nil
	}

	versionColumnName := serviceName + "Ver"
	if versionAttr, ok := nd.columns[versionColumnName]; ok {
		var version int64
		err := attributevalue.Unmarshal(versionAttr, &version)
		if err != nil {
			return nil, rmerror.NewRMError(err, "failed to unmarshal service version")
		}
		return &version, nil
	}

	return nil, nil
}

// Legacy handling: the only capabilities besides the services that a client or record from before roles could hold; any other entry never had a meaning.
var legacyRoles = []string{"bridge", "controller"}

// Legacy handling: splits a capabilities list from before docs/en/specs/node_reg.md#39-node-identity into services and roles, dropping unknown entries: ["s3","bridge","light"] -> (["s3"], ["bridge"]).
func LegacySplitCapabilities(capabilities []string) (services, roles []string) {
	for _, c := range capabilities {
		switch {
		case c == iotutil.ServiceS3 || c == iotutil.ServiceKVS:
			services = append(services, c)
		case slices.Contains(legacyRoles, c):
			roles = append(roles, c)
		}
	}
	return services, roles
}
