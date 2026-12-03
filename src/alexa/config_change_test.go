// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package alexa_skill

import (
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/notification"
)

func TestMarshalConfigChangeNegative(t *testing.T) {
	a := &AlexaNotification{}
	notif := &notification.Notification{NotificationType: notification.NotificationTypeConfigChange}
	if _, err := a.marshalConfigChange(notif); err == nil {
		t.Fatal("expected error for nil config change data")
	}
}

func TestMarshalConfigChangeDeleteUsesEventIDs(t *testing.T) {
	a := &AlexaNotification{}
	notif := &notification.Notification{
		NotificationType: notification.NotificationTypeConfigChange,
		GroupID:          "grp",
		ConfigChangeData: &notification.ConfigChangeNotification{
			NodeID:  "node1",
			Removed: []string{"Gone", "AlsoGone"},
		},
	}
	out, err := a.marshalConfigChange(notif)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	reports, ok := out.([]AlexaResponse)
	if !ok || len(reports) != 1 {
		t.Fatalf("expected one DeleteReport, got %#v", out)
	}
	if reports[0].Event.Header.Name != "DeleteReport" {
		t.Fatalf("expected DeleteReport, got %s", reports[0].Event.Header.Name)
	}
	p := (*reports[0].Event.Payload).(*DeleteReportPayload)
	if len(p.Endpoints) != 2 {
		t.Fatalf("expected 2 endpoints, got %d", len(p.Endpoints))
	}
	got := map[string]bool{}
	for _, ep := range p.Endpoints {
		got[ep.EndpointID] = true
	}
	if !got[GetEndpointId("node1", "Gone")] || !got[GetEndpointId("node1", "AlsoGone")] {
		t.Fatalf("unexpected endpoints: %#v", p.Endpoints)
	}
}
