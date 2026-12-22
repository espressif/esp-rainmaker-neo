/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import {
  FullSizeError,
  PageContainer,
} from "@espressif/dashboard-ui-components/components";
import { isClaimingDeployed } from "@/lib/config";
import ClaimingMainContent from "./_components/claiming-main-content";

export default function Claiming() {
  const { t } = useTranslation("claiming");

  // The sidebar hides this page without the claim stack, but a bookmarked URL still lands here.
  if (!isClaimingDeployed()) {
    return (
      <PageContainer maxWidth="xl" noGutters>
        <div className="py-5">
          <FullSizeError
            title={t("notDeployed.title", "Assisted claiming is not deployed")}
          >
            {t(
              "notDeployed.description",
              "Deploy the assisted-claiming stack to manage claim quotas.",
            )}
          </FullSizeError>
        </div>
      </PageContainer>
    );
  }

  return (
    <PageContainer maxWidth="xl" noGutters>
      <div className="flex flex-col gap-5 py-5">
        <ClaimingMainContent />
      </div>
    </PageContainer>
  );
}
