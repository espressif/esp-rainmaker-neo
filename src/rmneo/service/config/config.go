// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"math"
	"net/http"
	"slices"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/timeseries_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/matterbridge"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/mqtt"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var (
	ErrConfigNotWritable = errors.New("config write is only allowed for a node whose transport lets the app write it")
	ErrConfigInvalid     = errors.New("the config is not valid for this node")
)

// NodeCfg represents the configuration structure for a node.
type NodeCfg struct {
	DataModel string           `json:"data_model,omitempty"` // always "default", including for Matter nodes
	Devices   []NodeCfgDevice  `json:"devices,omitempty"`
	Services  []NodeCfgService `json:"services,omitempty"`
	Info      NodeCfgInfo      `json:"info"`
}
type NodeCfgDevice struct {
	ID         string               `json:"id"`
	Type       string               `json:"type"`              // example: esp.device.switch, esp.device.lightbulb, esp.device.other
	Primary    string               `json:"primary,omitempty"` // ID of the primary parameter
	Params     []NodeCfgDeviceParam `json:"params"`
	Attributes []NodeCfgDeviceAttr  `json:"attributes,omitempty"`
}

type NodeCfgDeviceParam struct {
	ID         string              `json:"id"`
	Type       string              `json:"type"`                 // example: esp.param.name, esp.param.power
	DataType   string              `json:"data_type"`            // bool, int, float, string, array
	Properties []string            `json:"properties,omitempty"` // read, write, persist, time_series, indexed
	Bounds     *NodeCfgParamBounds `json:"bounds,omitempty"`
	UIType     string              `json:"ui_type,omitempty"` // example: esp.ui.slider, esp.ui.toggle, esp.ui.hidden
	// ValidStrs is the compact spelling of an enumeration whose value is its own label, and
	// the one derived configs have emitted since mapping 1.1. It is declared here so a
	// consumer decoding through this struct keeps a string param's choices.
	ValidStrs []string `json:"valid_strs,omitempty"`
	// Unit is one of the canonical tokens below, or empty when the param is unitless.
	Unit string `json:"unit,omitempty"`
	// ValidValues labels specific values. Bounds describes only a numeric domain, so the two
	// may coexist on one param: esp.param.speed is 0..5, sliderable, and still wants
	// Off/Low/Medium/High.
	ValidValues []NodeCfgParamValueLabel `json:"valid_values,omitempty"`
}

// The canonical unit tokens a param may declare (generic data model section 1a; the set as of
// mapping 1.2). They are machine tokens and never display symbols — "celsius", never "°C" — so
// one unit on the wire keeps readings comparable across devices while the client owns the
// symbol and its localization.
//
// The set is open: a param may legitimately declare a token this build predates, and a consumer
// that cannot express one must degrade rather than guess at it.
const (
	UnitCelsius            = "celsius"
	UnitFahrenheit         = "fahrenheit"
	UnitKelvin             = "kelvin"
	UnitPercent            = "percent"
	UnitLux                = "lux"
	UnitKPa                = "kpa"
	UnitDegrees            = "degrees"
	UnitMinutes            = "minutes"
	UnitCubicMetersPerHour = "cubic_meters_per_hour"
)

// NodeCfgParamBounds is float64 because firmware writes a float param's bounds as floats, whole or not: {"min": 0.0, "max": 50.0, "step": 0.5}.
type NodeCfgParamBounds struct {
	Min  *float64 `json:"min,omitempty"`
	Max  *float64 `json:"max,omitempty"`
	Step *float64 `json:"step,omitempty"`
}

// NodeCfgParamValueLabel is one enumerated choice: the value the param itself carries, and the
// text a client displays for it. Value is the param's value — never a bridged protocol's — so an
// int, string or bool enumeration all use the same shape.
type NodeCfgParamValueLabel struct {
	Value interface{} `json:"value"`
	Label string      `json:"label"`
}

// maxExactInt is the largest integer a JSON number, decoded as a float64, holds exactly.
const maxExactInt = 1 << 53

// IntBounds reads whole-number bounds, a missing step as 1: {min:1, max:5} -> (1, 5, 1, true); {min:0, max:1, step:0.1} -> ok false.
func (p NodeCfgDeviceParam) IntBounds() (lo, hi, step int, ok bool) {
	if p.Bounds == nil || p.Bounds.Min == nil || p.Bounds.Max == nil {
		return 0, 0, 0, false
	}
	stepValue := 1.0
	if p.Bounds.Step != nil && *p.Bounds.Step > 0 {
		stepValue = *p.Bounds.Step
	}
	for _, bound := range []float64{*p.Bounds.Min, *p.Bounds.Max, stepValue} {
		if bound != math.Trunc(bound) || math.Abs(bound) > maxExactInt {
			return 0, 0, 0, false
		}
	}
	return int(*p.Bounds.Min), int(*p.Bounds.Max), int(stepValue), true
}

type NodeCfgDeviceAttr struct {
	Name  string      `json:"name"`
	Value interface{} `json:"value"`
}

type NodeCfgService struct {
	ID         string               `json:"id"`
	Type       string               `json:"type"`              // esp.service.time, esp.service.system
	Primary    string               `json:"primary,omitempty"` // ID of the primary parameter
	Params     []NodeCfgDeviceParam `json:"params,omitempty"`  // esp.param.tz, esp.param.tz_posix, esp.param.reboot, esp.param.factory-reset, esp.param.wifi-reset
	Attributes []NodeCfgDeviceAttr  `json:"attributes,omitempty"`
}

type NodeCfgInfo struct {
	Type      string `json:"type,omitempty"`
	FWVersion string `json:"fw_version"`
	Model     string `json:"model,omitempty"`
	Name      string `json:"name,omitempty"`
	// Manufacturer is the brand the device gives for itself. Optional, and expected to be
	// absent on most firmware; when present it overrides the deployment's configured brand in
	// voice-assistant integrations, so one image can ship under several brands.
	Manufacturer string `json:"manufacturer,omitempty"`
}

// ToNodeCfg converts a map or any compatible type to a NodeCfg struct. The error is returned
// rather than dropped: a config a node wrote with a mistyped field decodes to a zero value, and a
// caller that reads meaning out of the result — which parameters carry timeseries data, say —
// cannot tell "the node declared nothing" apart from "we could not read what it declared".
func ToNodeCfg(source any) (NodeCfg, error) {
	var nodeCfg NodeCfg
	if err := utils.ConvertAnyToAny(source, &nodeCfg); err != nil {
		return NodeCfg{}, rmerror.NewRMError(err, "failed to decode node config")
	}
	return nodeCfg, nil
}

// ToMap converts NodeCfg struct to map[string]interface{} for database storage
func (nc NodeCfg) ToMap() (map[string]interface{}, error) {
	var result map[string]interface{}
	if err := utils.ConvertAnyToAny(nc, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// ConfigService implements the NodeService interface for config functionality
type ConfigService struct {
	service.BaseService
}

// NewConfigService creates a new ConfigService
func NewConfigService() *ConfigService {
	return &ConfigService{
		BaseService: service.BaseService{
			Name: "config",
		},
	}
}

// Get retrieves the entire config data for a node
func (s *ConfigService) Get(rmngCtx *rmngctx.RmngContext, nodeID string) (interface{}, error) {
	// Check if user has permission to access this node
	if err := rmngCtx.IsAuthorized(utils.NodeGet, nodeID); err != nil {
		return nil, rmerror.NewRMError(err, "unauthorized access to node config")
	}

	// Get node details from DB
	nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngCtx)
	nodeDetails, err := nodeDetailsDB.GetNodeDetails(nodeID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get node details")
	}

	// If node details doesn't exist, return error
	if nodeDetails == nil {
		return nil, rmerror.NewRMError(nil, "Node has no config")
	}

	// Get config data from node details
	config, err := nodeDetails.GetServiceData(s.GetName())
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get config data")
	}

	// If config data doesn't exist, return error
	if config == nil {
		return nil, rmerror.NewRMError(nil, "Node has no config")
	}

	return config, nil
}

// SetNodeConfig stores the config a node uploads for itself and returns its record as it was before, which names what changed and whose hooks to invoke without a read.
func (s *ConfigService) SetNodeConfig(rmngCtx *rmngctx.RmngContext, data interface{}) (*node_details_db.NodeDetails, error) {
	if !principal.IsNode(rmngCtx) {
		return nil, rmerror.NewRMError(nil, "only nodes can upload their own config")
	}
	prior, err := node_details_db.NewNodeDetailsDB(rmngCtx).SetServiceDataForNode(rmngCtx.GetID(), s.GetName(), data)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to store node config")
	}
	return prior, nil
}

// Put stores a node's config for a user and fires its node-config-uploaded hook; row is the one group.GetUserNodeAccess returned.
func (s *ConfigService) Put(rmngCtx *rmngctx.RmngContext, nodeID string, data interface{}, row *group_node_db.GroupNode) error {
	nodeCloudTransport, err := authorizeAppWrite(rmngCtx, nodeID, row)
	if err != nil {
		return err
	}
	if err := checkAppConfig(data); err != nil {
		return err
	}
	if _, err := node_details_db.NewNodeDetailsDB(rmngCtx).SetServiceDataForNode(nodeID, s.GetName(), data); err != nil {
		return rmerror.NewRMError(err, "failed to store node config")
	}
	return hooks.OnNodeConfigUploaded(rmngCtx, hooks.Node{NodeID: nodeID, CloudTransport: nodeCloudTransport})
}

// checkAppConfig refuses a config that does not decode before it is stored, as every reader of the stored config decodes it the same way.
func checkAppConfig(data interface{}) error {
	doc, ok := data.(map[string]interface{})
	if !ok {
		return invalidConfig(nil, "config is not a JSON object")
	}
	if _, err := ToNodeCfg(doc); err != nil {
		return invalidConfig(err, "config does not decode")
	}
	return nil
}

func invalidConfig(err error, message string) error {
	return rmerror.NewRMError(errors.Join(ErrConfigInvalid, err), message).WithClientStatus(http.StatusBadRequest, ErrConfigInvalid.Error())
}

func authorizeAppWrite(rmngCtx *rmngctx.RmngContext, nodeID string, row *group_node_db.GroupNode) (string, error) {
	if err := rmngCtx.IsAuthorized(utils.NodePutConfig, nodeID); err != nil {
		return "", rmerror.NewRMError(err, "caller cannot write the node's config").WithClientStatus(http.StatusForbidden, "You don't have access to this node")
	}
	if row == nil || row.NodeID != nodeID {
		return "", rmerror.NewRMError(nil, "no group row for the node's config write")
	}

	nodeCloudTransport := row.CloudTransport
	cloudTransport, err := transport.Get(nodeCloudTransport)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to describe the node's transport")
	}
	if !cloudTransport.UserDirectWrite().Config {
		return "", notWritable()
	}
	if !transport.IsBuiltIn(nodeCloudTransport) && rmngCtx.IsAuthorized(utils.GroupWriteNodeConfigParams, row.GroupID) != nil {
		return "", rmerror.NewRMError(nil, "plugin node config from a non-primary user").WithClientStatus(http.StatusForbidden, "Only the group's primary user can write this node's config")
	}
	return nodeCloudTransport, nil
}

func notWritable() error {
	return rmerror.NewRMError(ErrConfigNotWritable, "config not writable").WithClientStatus(http.StatusForbidden, ErrConfigNotWritable.Error())
}

// Delete is not allowed for config service
func (s *ConfigService) Delete(rmngCtx *rmngctx.RmngContext, nodeID string) error {
	return rmerror.NewRMError(nil, "DELETE operation not allowed for config service")
}

// Register registers the ConfigService with the global service registry
func Register() {
	service.Registry().RegisterNodeService(NewConfigService())
}

const (
	propertyTimeSeries = "time_series"
	propertyIndexed    = "indexed"
)

// IsIndexed reports whether the param's reported value is mirrored to the indexed (iparams) shadow.
func (p NodeCfgDeviceParam) IsIndexed() bool {
	return slices.Contains(p.Properties, propertyIndexed)
}

// IsTimeSeries reports whether the param is recorded as timeseries: only time_series counts, not Classic's simple_ts.
func (p NodeCfgDeviceParam) IsTimeSeries() bool {
	return slices.Contains(p.Properties, propertyTimeSeries)
}

const TimezoneParamType = "esp.param.tz"

// HasTimezone reports whether a service declares the timezone param, so a caller can skip reading a shadow that holds none.
func (nc NodeCfg) HasTimezone() bool {
	_, _, ok := nc.timezoneParam()
	return ok
}

// timezoneParam: {"services": [{"id": "Time", "params": [{"id": "TZ", "type": "esp.param.tz"}]}]} -> ("Time", "TZ", true).
func (nc NodeCfg) timezoneParam() (serviceID, paramID string, ok bool) {
	for _, service := range nc.Services {
		for _, paramConfig := range service.Params {
			if paramConfig.Type == TimezoneParamType {
				return service.ID, paramConfig.ID, true
			}
		}
	}
	return "", "", false
}

// GetTimezone: {"Time": {"TZ": "Asia/Kolkata"}} -> "Asia/Kolkata"; "" when the config declares no timezone param.
func (nc NodeCfg) GetTimezone(params map[string]interface{}) string {
	serviceID, paramID, ok := nc.timezoneParam()
	if !ok {
		return ""
	}
	values, _ := params[serviceID].(map[string]interface{})
	tz, _ := values[paramID].(string)
	return tz
}

// The Location service and its params, found by type since firmware chooses the ids. The cloud writes the position; the device reports only the consent.
const (
	LocationServiceType = "esp.service.location"
	LatitudeParamType   = "esp.param.latitude"
	LongitudeParamType  = "esp.param.longitude"
	AltitudeParamType   = "esp.param.altitude"
	ConsentParamType    = "esp.param.consent"
)

// LocationServiceID: {"services": [{"id": "Where", "type": "esp.service.location"}]} -> ("Where", true); ok is false when the config declares none.
func (nc NodeCfg) LocationServiceID() (serviceID string, ok bool) {
	for _, service := range nc.Services {
		if service.Type == LocationServiceType {
			return service.ID, true
		}
	}
	return "", false
}

// HasLocationConsent reports whether the Location service declares the consent param, so a caller can skip reading a shadow that holds none.
func (nc NodeCfg) HasLocationConsent() bool {
	_, _, ok := nc.locationConsentParam()
	return ok
}

// locationConsentParam: {"services": [{"id": "Where", "type": "esp.service.location", "params": [{"id": "Consent", "type": "esp.param.consent"}]}]} -> ("Where", "Consent", true).
func (nc NodeCfg) locationConsentParam() (serviceID, paramID string, ok bool) {
	serviceID, ok = nc.LocationServiceID()
	if !ok {
		return "", "", false
	}
	consent, ok := nc.FindParamByType(serviceID, ConsentParamType)
	if !ok {
		return "", "", false
	}
	return serviceID, consent.ID, true
}

// GetLocationConsent: {"Where": {"Consent": false}} -> (false, true); ok is false when params hold no bool for the declared consent param.
func (nc NodeCfg) GetLocationConsent(params map[string]interface{}) (given, ok bool) {
	serviceID, paramID, ok := nc.locationConsentParam()
	if !ok {
		return false, false
	}
	values, _ := params[serviceID].(map[string]interface{})
	given, ok = values[paramID].(bool)
	return given, ok
}

// GetTimeSeriesParams names every key a time_series param's points may be stored under: devices "Light1" and "Light2" each with "Power" -> ["Light1.Power", "Light2.Power", "Power"]; a service param gets only "<service>.<param>".
func (nc NodeCfg) GetTimeSeriesParams() []timeseries_db.ParamKey {
	var qualified, bare []timeseries_db.ParamKey
	seen := map[timeseries_db.ParamKey]bool{}
	for _, device := range nc.Devices {
		for _, param := range device.Params {
			if !param.IsTimeSeries() {
				continue
			}
			qualified = append(qualified, timeseries_db.ParamKey{Name: device.ID + "." + param.ID, DataType: param.DataType})
			key := timeseries_db.ParamKey{Name: param.ID, DataType: param.DataType}
			if !seen[key] {
				seen[key] = true
				bare = append(bare, key)
			}
		}
	}
	for _, svc := range nc.Services {
		for _, param := range svc.Params {
			if param.IsTimeSeries() {
				qualified = append(qualified, timeseries_db.ParamKey{Name: svc.ID + "." + param.ID, DataType: param.DataType})
			}
		}
	}
	return append(qualified, bare...)
}

// GetParamValue reads raw as firmware coerces it to the param's data_type when it evaluates a trigger: a bool also from 0 or 1, an int only from a whole number, a float as float32; a write to the node is checked by typeMismatch, which refuses 0 or 1 for a bool.
func (p NodeCfgDeviceParam) GetParamValue(raw interface{}) (interface{}, bool) {
	switch p.DataType {
	case DataTypeBool:
		if boolean, ok := raw.(bool); ok {
			return boolean, true
		}
		number, ok := utils.ToNumber(raw)
		return number == 1, ok && (number == 0 || number == 1)
	case DataTypeInt:
		number, ok := utils.ToNumber(raw)
		if !ok {
			return nil, false
		}
		integer, ok := utils.ToInt64(number)
		return integer, ok
	case DataTypeFloat:
		number, ok := utils.ToNumber(raw)
		return float32(number), ok
	case DataTypeString:
		text, ok := raw.(string)
		return text, ok
	}
	return nil, false
}
