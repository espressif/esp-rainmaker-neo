// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const route = "/v1/user/custom-data"

func userIdentity(userID string) events.APIGatewayRequestIdentity {
	return events.APIGatewayRequestIdentity{CognitoIdentityID: userID, CognitoAuthenticationProvider: test_utils.OIDCAuthProvider(userID)}
}

func callUserCustomDataHandler(method string, identity events.APIGatewayRequestIdentity, body string, query map[string]string) events.APIGatewayProxyResponse {
	response, err := handleRequest(context.Background(), events.APIGatewayProxyRequest{
		HTTPMethod:            method,
		Resource:              route,
		Path:                  route,
		Body:                  body,
		QueryStringParameters: query,
		RequestContext:        events.APIGatewayProxyRequestContext{Identity: identity},
	})
	Expect(err).NotTo(HaveOccurred())
	return response
}

var _ = Describe("User custom data", func() {
	const (
		userID  = "ucd-user"
		otherID = "ucd-other"
		nodeID  = "ucd-node"
	)
	var (
		mockDB  *mock.DynamoDBMock
		userCtx *rmngctx.RmngContext
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		mockDB = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		_, userCtx = test_utils.SetupTestUser(context.Background(), userID, userID+"@example.com")
		test_utils.SetupTestUser(context.Background(), otherID, otherID+"@example.com")
	})

	It("reads {} before the first write", func() {
		response := callUserCustomDataHandler("GET", userIdentity(userID), "", nil)
		Expect(response.StatusCode).To(Equal(http.StatusOK))
		Expect(response.Body).To(MatchJSON(`{}`))
	})

	It("writes the user's keys with usr as the only role and reads them back, narrowed by keys", func() {
		patch := callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"last_home": {"v": "g1"}, "units": {"v": {"temp": "C"}}}}`, nil)
		Expect(patch.StatusCode).To(Equal(http.StatusOK))
		Expect(patch.Body).To(MatchJSON(`{"last_home": {"v": "g1", "p": {"r": ["usr"], "rw": ["usr"]}}, "units": {"v": {"temp": "C"}, "p": {"r": ["usr"], "rw": ["usr"]}}}`))

		merged := callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"units": {"v": {"wind": "kmh"}}, "last_home": null}}`, nil)
		Expect(merged.StatusCode).To(Equal(http.StatusOK))
		Expect(merged.Body).To(MatchJSON(`{"units": {"v": {"temp": "C", "wind": "kmh"}, "p": {"r": ["usr"], "rw": ["usr"]}}}`))

		get := callUserCustomDataHandler("GET", userIdentity(userID), "", map[string]string{"keys": "units,missing"})
		Expect(get.StatusCode).To(Equal(http.StatusOK))
		Expect(get.Body).To(MatchJSON(merged.Body))
	})

	It("leaves the stored item alone on an empty patch, merges one key and deletes another", func() {
		stored := func() map[string]custom_data_db.ValueWithPerms {
			return test_utils.CustomDataItemsByRole(custom_data_db.NewCustomDataDB(userCtx), custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeUser, EntityID: userID})[customdata.RoleUser]
		}
		noPerms := custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}
		Expect(callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"units": {"v": {"temp": "C"}}, "theme": {"v": "dark"}}}`, nil).StatusCode).To(Equal(http.StatusOK))
		written := map[string]custom_data_db.ValueWithPerms{"units": {Val: map[string]any{"temp": "C"}, Perms: noPerms}, "theme": {Val: "dark", Perms: noPerms}}
		Expect(stored()).To(Equal(written))

		mockDB.ProfileReset()
		Expect(callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {}}`, nil).StatusCode).To(Equal(http.StatusOK))
		Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount).To(BeZero())
		Expect(stored()).To(Equal(written))

		Expect(callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"units": {"v": {"wind": "kmh"}}}}`, nil).StatusCode).To(Equal(http.StatusOK))
		Expect(json.Marshal(stored()["units"].Val)).To(MatchJSON(`{"temp": "C", "wind": "kmh"}`))
		Expect(stored()["units"].Perms).To(Equal(noPerms))
		Expect(stored()["theme"]).To(Equal(written["theme"]))

		Expect(callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"theme": null}}`, nil).StatusCode).To(Equal(http.StatusOK))
		Expect(stored()).To(HaveLen(1))
		Expect(stored()).To(HaveKey("units"))
	})

	It("keeps each user's data apart", func() {
		Expect(callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"theme": {"v": "dark"}}}`, nil).StatusCode).To(Equal(http.StatusOK))
		Expect(callUserCustomDataHandler("GET", userIdentity(otherID), "", nil).Body).To(MatchJSON(`{}`))
		Expect(callUserCustomDataHandler("DELETE", userIdentity(otherID), "", nil).StatusCode).To(Equal(http.StatusNoContent))
		Expect(callUserCustomDataHandler("GET", userIdentity(userID), "", nil).Body).To(ContainSubstring("theme"))
	})

	It("clears every key, and clearing no data is 204 too", func() {
		Expect(callUserCustomDataHandler("DELETE", userIdentity(userID), "", nil).StatusCode).To(Equal(http.StatusNoContent))
		Expect(callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"theme": {"v": "dark"}}}`, nil).StatusCode).To(Equal(http.StatusOK))
		Expect(callUserCustomDataHandler("DELETE", userIdentity(userID), "", nil).StatusCode).To(Equal(http.StatusNoContent))
		Expect(callUserCustomDataHandler("GET", userIdentity(userID), "", nil).Body).To(MatchJSON(`{}`))
	})

	DescribeTable("refuses a bad PATCH without writing",
		func(body string, status int) {
			response := callUserCustomDataHandler("PATCH", userIdentity(userID), body, nil)
			Expect(response.StatusCode).To(Equal(status))
			Expect(test_utils.CustomDataItemsByRole(custom_data_db.NewCustomDataDB(userCtx), custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeUser, EntityID: userID})).To(BeEmpty())
		},
		Entry("a group role in perms", `{"custom_data": {"theme": {"v": "dark", "p": {"r": ["sec"]}}}}`, http.StatusBadRequest),
		Entry("a product key", `{"custom_data": {"_ver": {"v": 1}}}`, http.StatusBadRequest),
		Entry("an unknown field", `{"custom_data": {"theme": {"value": "dark"}}}`, http.StatusBadRequest),
		Entry("no custom_data", `{}`, http.StatusBadRequest),
		Entry("custom_data as a number", `{"custom_data": 5}`, http.StatusBadRequest),
		Entry("custom_data as an array", `{"custom_data": [1]}`, http.StatusBadRequest),
		Entry("custom_data as a string", `{"custom_data": "x"}`, http.StatusBadRequest),
		Entry("custom_data as null", `{"custom_data": null}`, http.StatusBadRequest),
		Entry("not JSON", `{"custom_data":`, http.StatusBadRequest),
		Entry("a body over 64 KB", `{"custom_data": {"blob": {"v": "`+strings.Repeat("a", 64*1024)+`"}}}`, http.StatusRequestEntityTooLarge),
	)

	DescribeTable("refuses a caller that is not a signed-in user",
		func(method string) {
			test_utils.ManuallyAddNodeToGroup(context.Background(), "ucd-group", nodeID)
			Expect(callUserCustomDataHandler(method, test_utils.DeviceIdentity(nodeID), `{"custom_data": {"theme": {"v": "dark"}}}`, nil).StatusCode).To(Equal(http.StatusForbidden))
			Expect(callUserCustomDataHandler(method, events.APIGatewayRequestIdentity{}, "", nil).StatusCode).To(Equal(http.StatusUnauthorized))
		},
		Entry("GET", "GET"),
		Entry("PATCH", "PATCH"),
		Entry("DELETE", "DELETE"),
	)

	It("answers 405 to any other method", func() {
		Expect(callUserCustomDataHandler("POST", userIdentity(userID), "", nil).StatusCode).To(Equal(http.StatusMethodNotAllowed))
	})

	It("costs one read per GET, and one read and one write per PATCH, the first included", func() {
		counts := func() []int {
			access := mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable]
			return []int{access.ReadCount, access.WriteCount}
		}
		mockDB.ProfileReset()
		callUserCustomDataHandler("GET", userIdentity(userID), "", nil)
		Expect(counts()).To(Equal([]int{1, 0}))

		mockDB.ProfileReset()
		callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"theme": {"v": "dark"}}}`, nil)
		Expect(counts()).To(Equal([]int{1, 1}))

		mockDB.ProfileReset()
		callUserCustomDataHandler("PATCH", userIdentity(userID), `{"custom_data": {"theme": {"v": "light"}}}`, nil)
		Expect(counts()).To(Equal([]int{1, 1}))
	})
})

func TestUserCustomData(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "User Custom Data Suite")
}
