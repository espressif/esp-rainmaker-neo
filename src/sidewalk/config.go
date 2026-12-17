// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package sidewalk is shared by the Sidewalk handlers; the transport itself is src/sidewalk/transport.
package sidewalk

import (
	"errors"
	"maps"
	"math"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ErrNoUsableConfig marks a node whose stored config is missing or cannot be used, which no retry of the same message fixes. ErrNoConfig and ErrInvalidConfig wrap it.
var ErrNoUsableConfig = errors.New("node has no usable stored config")

// ErrNoConfig marks a node with no config stored: one between its claim and the app's upload.
var ErrNoConfig error = rmerror.NewRMError(ErrNoUsableConfig, "no config is stored")

// ErrInvalidConfig marks a stored config codec.BuildKeyTable refuses.
var ErrInvalidConfig error = rmerror.NewRMError(ErrNoUsableConfig, "it builds no key table")

// LoadNodeConfig reads the node's record, and from it the config the phone app uploaded at setup and its key table: one read. A failed read is returned without ErrNoUsableConfig, so the invocation is retried; every other failure wraps it and still returns the record.
func LoadNodeConfig(rctx *rmngctx.RmngContext, nodeID string) (*node_details_db.NodeDetails, *config.NodeCfg, codec.KeyTable, error) {
	if err := rctx.SetAllow(utils.NodeGet, nodeID); err != nil {
		return nil, nil, codec.KeyTable{}, rmerror.NewRMError(err, "failed to grant the node read")
	}
	details, err := node.GetRecord(rctx, nodeID)
	if err != nil {
		return nil, nil, codec.KeyTable{}, rmerror.NewRMError(err, "failed to read the node's record")
	}
	nodeCfg, keys, err := NodeConfig(details)
	return details, nodeCfg, keys, err
}

// NodeConfig decodes the config on a record the caller already holds and builds its key table. The stored document must be decoded JSON, as the upload route writes it: a Go NodeCfg stored as-is lands under its Go field names and reads back empty.
func NodeConfig(details *node_details_db.NodeDetails) (*config.NodeCfg, codec.KeyTable, error) {
	cfgData, err := details.GetServiceData(config.NewConfigService().GetName())
	if err != nil {
		return nil, codec.KeyTable{}, rmerror.NewRMError(errors.Join(ErrNoUsableConfig, err), "config cannot be read")
	}
	if cfgData == nil {
		return nil, codec.KeyTable{}, ErrNoConfig
	}
	doc, ok := cfgData.(map[string]interface{})
	if !ok {
		return nil, codec.KeyTable{}, rmerror.NewRMError(ErrNoUsableConfig, "config is not a document")
	}
	nodeCfg, err := decodeConfig(doc)
	if err != nil {
		return nil, codec.KeyTable{}, rmerror.NewRMError(errors.Join(ErrNoUsableConfig, err), "config does not decode")
	}
	keys, err := codec.BuildKeyTable(doc)
	if err != nil {
		return nil, codec.KeyTable{}, rmerror.NewRMError(errors.Join(ErrInvalidConfig, err), "key table cannot be built")
	}
	return nodeCfg, keys, nil
}

// decodeConfig decodes doc as core does, after normalizeParam, so one field core cannot hold does not make the whole node unusable.
func decodeConfig(doc map[string]interface{}) (*config.NodeCfg, error) {
	var own map[string]interface{}
	if err := utils.ConvertAnyToAny(doc, &own); err != nil {
		return nil, rmerror.NewRMError(err, "failed to copy the config")
	}
	for _, section := range []string{"devices", "services"} {
		owners, _ := own[section].([]interface{})
		for _, entry := range owners {
			owner, _ := entry.(map[string]interface{})
			params, _ := owner["params"].([]interface{})
			for _, param := range params {
				normalizeParam(param)
			}
		}
	}
	nodeCfg, err := config.ToNodeCfg(own)
	if err != nil {
		return nil, err
	}
	return &nodeCfg, nil
}

// maxExactInt is the largest integer a JSON number, decoded as a float64, holds exactly.
const maxExactInt = 1 << 53

// normalizeParam edits a decoded param in place, lowering data_type and dropping a valid_strs or a bound core cannot hold: {"data_type": "String", "valid_strs": "off"} -> {"data_type": "string"}; {"bounds": {"min": 0, "step": 0.1}} -> {"bounds": {"min": 0}}. BuildKeyTable still refuses a malformed valid_strs on a parameter that travels.
func normalizeParam(value interface{}) {
	param, ok := value.(map[string]interface{})
	if !ok {
		return
	}
	if dataType, ok := param["data_type"].(string); ok {
		param["data_type"] = codec.NormalizeDataType(dataType)
	}
	if strs, ok := param["valid_strs"]; ok && !codec.IsStringList(strs) {
		delete(param, "valid_strs")
	}
	bounds, _ := param["bounds"].(map[string]interface{})
	maps.DeleteFunc(bounds, func(_ string, bound interface{}) bool {
		number, ok := bound.(float64)
		return !ok || number != math.Trunc(number) || math.Abs(number) > maxExactInt
	})
}
