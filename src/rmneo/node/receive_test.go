// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("what a plugin receives for its node", func() {
	var (
		lambdaMock *mock.LambdaMock
		shadows    *mock.IoTDataPlaneMock
		target     *node.Node
		rctx       *rmngctx.RmngContext
		seen       []transport.PresenceEvent
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeError = nil
		shadows = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
		seen = nil
		mock.LambdaHandlerMap[node.ConnectionFunctionName] = func(_ context.Context, payload []byte) ([]byte, error) {
			var event transport.PresenceEvent
			Expect(json.Unmarshal(payload, &event)).To(Succeed())
			seen = append(seen, event)
			return nil, nil
		}
		DeferCleanup(func() { delete(mock.LambdaHandlerMap, node.ConnectionFunctionName) })
		target = node.NewNode("plugin-1")
		target.SetNodesGroups(group_node_db.NodesGroups{Group: "g1", CloudTransport: "fake"})
		rctx = rmngctx.NewRmngContextWithNode(context.Background(), target, "plugin-1")
	})

	Describe("ReceivePresence", func() {
		It("online: marks both shadows online and records the session", func() {
			Expect(target.ReceivePresence(rctx, node.Presence{Online: true})).To(Succeed())
			Expect(seen).To(HaveLen(1))
			Expect(seen[0].EventType).To(Equal("connected"))
			Expect(seen[0].ThingName).To(Equal("plugin-1"))
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).To(ContainSubstring(`"online":true`))
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(ContainSubstring(`"online":true`))
		})

		It("online: writes the indexed data beside the flag in the one iparams update", func() {
			tags := &node.Data{Device: &node.TagsObj{Tags: map[string]interface{}{"type": "Light"}}}
			Expect(target.ReceivePresence(rctx, node.Presence{Online: true, Data: tags})).To(Succeed())
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(And(ContainSubstring(`"online":true`), ContainSubstring(`"Light"`)))
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).NotTo(ContainSubstring(`"Light"`))
		})

		It("offline: hands the connection handler a disconnect with its reason and writes no shadow", func() {
			Expect(target.ReceivePresence(rctx, node.Presence{DisconnectReason: "silent"})).To(Succeed())
			Expect(seen).To(HaveLen(1))
			Expect(seen[0].EventType).To(Equal("disconnected"))
			Expect(seen[0].DisconnectReason).To(Equal("silent"))
			Expect(shadows.Shadows).NotTo(HaveKey("plugin-1"))
		})

		It("fails when the connection handler cannot be reached", func() {
			lambdaMock.InvokeError = errors.New("throttled")
			Expect(target.ReceivePresence(rctx, node.Presence{Online: true})).NotTo(Succeed())
			Expect(target.ReceivePresence(rctx, node.Presence{})).NotTo(Succeed())
		})
	})

	Describe("ReceiveParams", func() {
		It("writes the params shadow and, for indexed params, iparams with online=true", func() {
			reported := node.ReportedOrDesiredShadow{Params: map[string]interface{}{"Light": map[string]interface{}{"Power": true}}}
			Expect(target.ReceiveParams(rctx, reported, map[string]interface{}{"Light": map[string]interface{}{"Power": true}})).To(Succeed())
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).To(ContainSubstring(`"Power":true`))
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(And(ContainSubstring(`"online":true`), ContainSubstring(`"Power":true`)))
		})

		It("leaves iparams alone when nothing is indexed", func() {
			Expect(target.ReceiveParams(rctx, node.ReportedOrDesiredShadow{Params: map[string]interface{}{"k": 1}}, nil)).To(Succeed())
			Expect(shadows.Shadows["plugin-1"]).To(HaveKey("params-g1"))
			Expect(shadows.Shadows["plugin-1"]).NotTo(HaveKey("iparams"))
		})
	})
})
