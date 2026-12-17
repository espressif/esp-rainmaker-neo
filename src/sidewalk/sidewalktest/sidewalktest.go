// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package sidewalktest seeds what a claim, an association and a config upload leave behind, for the Sidewalk handlers' unit tests. Every write goes through the same DB code the handlers use.
package sidewalktest

import (
	"context"
	"encoding/json"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var Alias = sidewalktransport.Alias

// OtherPlugin is a second plugin transport, for a node that is on a plugin but not on Sidewalk.
type OtherPlugin struct{ sidewalktransport.Transport }

func (OtherPlugin) Name() string { return "otherplugin" }

func systemCtx() *rmngctx.RmngContext {
	return rmngctx.NewRmngContext(utils.NewSystemActor())
}

// ClaimNode leaves nodeID's record the way a finished claim does: a Sidewalk node naming wirelessDeviceID.
func ClaimNode(nodeID, wirelessDeviceID string) error {
	rctx := systemCtx()
	if err := node.ClaimForPlugin(rctx, nodeID, sidewalktransport.Name, nil); err != nil {
		return err
	}
	_, err := node.RecordAlias(rctx, nodeID, Alias, "", wirelessDeviceID)
	return err
}

// GroupNode adds nodeID to groupID the way association does: on a plugin transport, copying the id its record names, or on its own session when transport is empty.
func GroupNode(groupID, nodeID, transport string) error {
	nodeTransports := group_node_db.MQTTNode
	if transport != "" {
		nodeTransports = group_node_db.PluginNode(transport, false)
		record, err := Record(nodeID)
		if err != nil {
			return err
		}
		nodeTransports.Alias = record.Alias(Alias)
	}
	return group_node_db.NewGroupNodeDB(systemCtx()).AddNode(groupID, nodeID, nodeTransports, nil)
}

// Record reads nodeID's record; nil when there is none.
func Record(nodeID string) (*node_details_db.NodeDetails, error) {
	return node.GetRecord(systemCtx(), nodeID)
}

// Doc is cfg as the upload route stores it, decoded JSON with snake_case keys, each param named in ids carrying its value as its code: Doc(cfg, map[string]any{"Light.Power": 1}) gives Light's Power param "code": 1. A Go struct stored as-is lands under its field names and reads back empty.
func Doc(cfg config.NodeCfg, ids map[string]any) map[string]interface{} {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		panic(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(encoded, &doc); err != nil {
		panic(err)
	}
	eachParam(doc, func(ref string, param map[string]interface{}) {
		if id, ok := ids[ref]; ok {
			param[codec.CodeField] = id
		}
	})
	return doc
}

// SetValidStrs gives the param ref, "Device.Param", in a Doc an enum's valid_strs.
func SetValidStrs(doc map[string]interface{}, ref string, strs ...string) {
	list := make([]interface{}, len(strs))
	for i, validStr := range strs {
		list[i] = validStr
	}
	found := false
	eachParam(doc, func(paramRef string, param map[string]interface{}) {
		if paramRef == ref {
			param["valid_strs"] = list
			found = true
		}
	})
	if !found {
		panic("sidewalktest: no param " + ref)
	}
}

func eachParam(doc map[string]interface{}, fn func(ref string, param map[string]interface{})) {
	for _, section := range []string{"devices", "services"} {
		owners, _ := doc[section].([]interface{})
		for _, ownerItem := range owners {
			owner := ownerItem.(map[string]interface{})
			params, _ := owner["params"].([]interface{})
			for _, paramItem := range params {
				param := paramItem.(map[string]interface{})
				fn(owner["id"].(string)+"."+param["id"].(string), param)
			}
		}
	}
}

// StoreConfig stores doc as the node's config, the way the upload route does.
func StoreConfig(nodeID string, doc map[string]interface{}) error {
	sidewalkNode := node.NewNode(nodeID)
	_, err := config.NewConfigService().SetNodeConfig(rmngctx.NewRmngContextWithNode(context.Background(), sidewalkNode, nodeID), doc)
	return err
}
