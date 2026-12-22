/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import {
  Alert,
  Skeleton,
} from "@espressif/dashboard-ui-components/components";
import { useClaimingConfig } from "@/api/claiming";
import { isClaimingActive } from "../../_utils/claiming-config.utils";
import DefaultQuotaCard from "../default-quota-card";
import EnableClaimingCard from "../enable-claiming-card";
import QuotaOverridesCard from "../quota-overrides-card";

/** Picks the view from runtime state: the enable panel while claiming is off, the quota management once it is on. */
export default function ClaimingMainContent() {
  const { t } = useTranslation("claiming");
  const { data, isLoading, error } = useClaimingConfig();

  if (isLoading) {
    return <Skeleton className="h-40 w-full" />;
  }

  if (error || !data) {
    return (
      <Alert
        hideIcon
        type="error"
        variant="soft"
        description={t("configFetchError", "Failed to load the claiming configuration.")}
      />
    );
  }

  if (!isClaimingActive(data)) {
    return <EnableClaimingCard claimingConfig={data} />;
  }

  return (
    <>
      <DefaultQuotaCard config={data.config} />
      <QuotaOverridesCard />
    </>
  );
}
