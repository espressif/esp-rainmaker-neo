// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport

// External contract: json tags match the AWS IoT lifecycle event, which rmng-node-conn also takes.
type PresenceEvent struct {
	ClientID                  string `json:"clientId"`
	ThingName                 string `json:"thingName,omitempty"`
	EventType                 string `json:"eventType"`
	Timestamp                 int64  `json:"timestamp"`
	SessionID                 string `json:"sessionIdentifier"`
	PrincipalID               string `json:"principalIdentifier"`
	IPAddress                 string `json:"ipAddress"`
	VersionNumber             int    `json:"versionNumber"`
	ClientInitiatedDisconnect bool   `json:"clientInitiatedDisconnect,omitempty"`
	DisconnectReason          string `json:"disconnectReason,omitempty"`
}
