/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { Gauge } from "lucide-react";
import { SectionCard } from "@espressif/dashboard-ui-components/components";
import { CLAIMING_MODE_LABELS, isClaimingMode } from "../../_utils/claiming-config.utils";
import type { DefaultQuotaCardProps } from "./default-quota-card.props";

/** The active claiming mode and the quota every user without an override gets. */
export default function DefaultQuotaCard({ config }: DefaultQuotaCardProps) {
  const { t } = useTranslation("claiming");
  const modeLabel = isClaimingMode(config.mode) ? CLAIMING_MODE_LABELS[config.mode] : null;

  return (
    <SectionCard
      icon={<Gauge className="h-5 w-5" aria-hidden />}
      primaryText={t("defaultQuota.heading", "Default claim quota")}
      secondaryText={t(
        "defaultQuota.secondaryText",
        "The number of nodes a user can claim when no override is set for them.",
      )}
      allowCollapse={false}
      color="silver"
      variant="outline"
      size="lg"
    >
      <dl className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div>
          <dt className="text-sm text-muted-foreground">
            {t("defaultQuota.mode", "Claiming mode")}
          </dt>
          <dd className="mt-1 text-base font-medium">
            {modeLabel ? t(modeLabel.labelKey, modeLabel.fallback) : config.mode}
          </dd>
        </div>
        <div>
          <dt className="text-sm text-muted-foreground">
            {t("defaultQuota.maxNodes", "Nodes per user")}
          </dt>
          <dd className="mt-1 text-base font-medium">{config.max_nodes_per_claimant}</dd>
        </div>
      </dl>
    </SectionCard>
  );
}
