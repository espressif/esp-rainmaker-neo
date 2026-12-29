// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// What follows a Sidewalk node's configuration upload: check its parameter ids, mark the node present and seed its fleet-index identity (docs/en/specs/sidewalk.md section 7).
package main

import (
	"errors"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/aws/aws-lambda-go/lambda"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var errNoGroupYet = errors.New("the node_id index names no group for the node yet")

var handleConfigUploaded = hooks.NodeConfigUploadedLambdaHandler(sidewalktransport.Transport{}, onNodeConfigUploaded)

func onNodeConfigUploaded(rctx *rmngctx.RmngContext, upload hooks.NodeConfigUpload) error {
	nodeCfg, _, err := sidewalk.NodeConfig(upload.Details)
	if errors.Is(err, sidewalk.ErrNoConfig) {
		// Retried: the hook fires after the write, so a missing config is a race.
		return rmerror.NewRMError(err, "failed to read the node's config")
	}
	if err != nil {
		// Not retried, as the stored document stays the same; the node is still marked present, so the app can show it and the user can upload again.
		rlog.Warn(rctx).Err(err).Msg("Sidewalk node's config builds no key table; the node cannot be controlled")
	}

	// The row names the shadow the writes below go to.
	groups, err := group.GetNodesGroup(rctx, upload.NodeID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's group row")
	}
	// Returned so Lambda retries: the node_id index can trail the association that preceded the upload.
	if groups.Group == "" {
		return rmerror.NewRMError(errNoGroupYet, "the node_id index names no group for the node")
	}
	sidewalkNode := node.NewNode(upload.NodeID)
	sidewalkNode.SetNodesGroups(groups)

	// iparams carries the device tags the admin dashboard's type, model and firmware filters read; nothing else writes them. An unusable config yields none.
	presence := node.Presence{Online: true}
	if nodeCfg != nil {
		presence.Data = &node.Data{Device: &node.TagsObj{Tags: map[string]interface{}{
			"type":       nodeCfg.Info.Type,
			"model":      nodeCfg.Info.Model,
			"fw_version": nodeCfg.Info.FWVersion,
		}}}
	}
	// Without online=true the app's SDK drops the MQTT transport its to-node messages to a Sidewalk node travel on, and every control throws NODE_UNREACHABLE. A Sidewalk node never goes offline: it holds no session to lose.
	if err := sidewalkNode.ReceivePresence(rmngctx.NewRmngContextWithCtx(rctx.Context, sidewalkNode), presence); err != nil {
		return rmerror.NewRMError(err, "failed to write the node's presence and tags")
	}

	rlog.Debug(rctx).Msg("Sidewalk node is present and indexed")
	return nil
}

func main() {
	lambda.Start(handleConfigUploaded)
}
