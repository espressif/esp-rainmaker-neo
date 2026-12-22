/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { TFunction } from "i18next";
import type { SidebarGroupConfig } from "@espressif/dashboard-ui-components/components";
import { sidebarIcons } from "./sidebar-icons.config";
import { isAlexaEnabled, isClaimingDeployed, isGvaEnabled, isSmartThingsEnabled } from "@/lib/config";

export function getSettingsSidebarGroup(t: TFunction): SidebarGroupConfig {
  const group = sidebarIcons.settings;
  return {
    id: "settings",
    label: t("sidebar.settings", "Settings"),
    icon: group.icon,
    defaultExpanded: true,
    items: [
      // Always present, so it stays first: /home/settings redirects here whichever voice-assistant stacks are deployed.
      {
        id: "push-notifications",
        label: t("sidebar.pushNotifications", "Push notifications"),
        icon: group.items["push-notifications"],
        path: "/home/settings/push-notifications",
      },
      // Each assistant ships as its own stack; with none deployed the page has
      // no tabs to show, so the entry is omitted rather than linking to it.
      ...(isAlexaEnabled() || isGvaEnabled() || isSmartThingsEnabled()
        ? [
            {
              id: "voice-assistants",
              label: t("sidebar.voiceAssistants", "Voice assistants"),
              icon: group.items["voice-assistants"],
              path: "/home/settings/voice-assistants",
            },
          ]
        : []),
      // Assisted claiming is its own optional stack; without it the admin API the page calls does not exist.
      ...(isClaimingDeployed()
        ? [
            {
              id: "claiming",
              label: t("sidebar.claiming", "Assisted claiming"),
              icon: group.items.claiming,
              path: "/home/settings/claiming",
            },
          ]
        : []),
      {
        id: "post-deployment",
        label: t("sidebar.postDeployment", "Post-Deployment"),
        icon: group.items["post-deployment"],
        path: "/home/settings/post-deployment",
      },
      {
        id: "branding",
        label: t("sidebar.branding", "Branding"),
        icon: group.items.branding,
        path: "/home/settings/branding",
      },
    ],
  };
}
