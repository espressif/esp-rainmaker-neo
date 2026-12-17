// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

func Publish(ctx context.Context, topic string, payload map[string]interface{}) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return rmerror.NewRMError(err, "failed to marshal the payload for "+topic)
	}
	if _, err := awscommon.GetIoTDataPlaneClient().Publish(ctx, &iotdataplane.PublishInput{Topic: aws.String(topic), Payload: body, Qos: 1}); err != nil {
		return rmerror.NewRMError(err, "failed to publish on "+topic)
	}
	return nil
}

// ToNodeEvent is the projection of the plugin's rule: SELECT topic() as topic, timestamp() as sent_at, * as payload.
type ToNodeEvent struct {
	Topic string `json:"topic"`
	// Unix milliseconds.
	SentAt  int64                  `json:"sent_at"`
	Payload map[string]interface{} `json:"payload"`
	// Member is set only by core's group control, which invokes the Lambda directly, so the Lambda can skip its row read.
	Member json.RawMessage `json:"member,omitempty"`
}

// ToNodeFunctionName has a Python twin, transport_to_node_function_name: "custom" -> "rmng-custom-to-node".
func ToNodeFunctionName(name string) string {
	return "rmng-" + name + "-to-node"
}

// PluginParamsTopic: ("custom", "n1", "params-g1") -> "rainmaker_custom/nodes/n1/user/params-g1/params".
func PluginParamsTopic(name, nodeID, shadow string) string {
	return fmt.Sprintf("rainmaker_%s/nodes/%s/user/%s/params", name, nodeID, shadow)
}

// PluginFromCloudTopic: ("custom", "n1") -> "rainmaker_custom/nodes/n1/from_cloud".
func PluginFromCloudTopic(name, nodeID string) string {
	return fmt.Sprintf("rainmaker_%s/nodes/%s/from_cloud", name, nodeID)
}

func splitPluginTopic(name, topic string) (nodeID string, rest []string, ok bool) {
	parts := strings.Split(topic, "/")
	if len(parts) < 4 || parts[0] != "rainmaker_"+name || parts[1] != "nodes" || parts[2] == "" {
		return "", nil, false
	}
	return parts[2], parts[3:], true
}

func ParsePluginParamsTopic(name, topic string) (nodeID, shadow string, err error) {
	nodeID, rest, ok := splitPluginTopic(name, topic)
	if !ok || len(rest) != 3 || rest[0] != "user" || rest[1] == "" || rest[2] != "params" {
		return "", "", rmerror.NewRMError(nil, fmt.Sprintf("not a %s params topic: %q", name, topic))
	}
	return nodeID, rest[1], nil
}

func ParsePluginFromCloudTopic(name, topic string) (string, error) {
	nodeID, rest, ok := splitPluginTopic(name, topic)
	if !ok || len(rest) != 1 || rest[0] != "from_cloud" {
		return "", rmerror.NewRMError(nil, fmt.Sprintf("not a %s from_cloud topic: %q", name, topic))
	}
	return nodeID, nil
}

// SendPluginParams publishes rather than invokes, so a user's own publish and core's take the same rule.
func SendPluginParams(ctx context.Context, name, nodeID, shadow string, params map[string]interface{}) error {
	return Publish(ctx, PluginParamsTopic(name, nodeID, shadow), params)
}

func SendPluginFromCloud(ctx context.Context, name, nodeID string, payload map[string]interface{}) error {
	return Publish(ctx, PluginFromCloudTopic(name, nodeID), payload)
}

// SendPluginGroupControl invokes the to-node Lambda directly with the group control message and what node read about the member, saving a publish, a row read and a record read per member.
func SendPluginGroupControl(ctx context.Context, name, nodeID, shadow string, member json.RawMessage, control map[string]interface{}, sentAt time.Time) error {
	event := ToNodeEvent{Topic: PluginParamsTopic(name, nodeID, shadow), Payload: control, Member: member}
	if !sentAt.IsZero() {
		event.SentAt = sentAt.UnixMilli()
	}
	if err := lambdautil.InvokeAsync(ctx, ToNodeFunctionName(name), event); err != nil {
		return rmerror.NewRMError(err, "failed to hand the member's group control message to "+name)
	}
	return nil
}
