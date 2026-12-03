// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package gva

import (
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/notification"
)

func TestGVAMarshalConfigChangeReturnsRequestSync(t *testing.T) {
	g := &GVANotification{}
	notif := &notification.Notification{
		NotificationType: notification.NotificationTypeConfigChange,
		ConfigChangeData: &notification.ConfigChangeNotification{
			NodeID: "n1", Added: []string{"A"},
		},
	}
	out, err := g.Marshal(notif)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	reqs, ok := out.([]GVARequestSyncRequest)
	if !ok || len(reqs) != 1 {
		t.Fatalf("expected []GVARequestSyncRequest, got %T %#v", out, out)
	}
}

func TestGVAMarshalConfigChangeNilData(t *testing.T) {
	g := &GVANotification{}
	notif := &notification.Notification{NotificationType: notification.NotificationTypeConfigChange}
	if _, err := g.Marshal(notif); err == nil {
		t.Fatal("expected error for nil config change data")
	}
}
