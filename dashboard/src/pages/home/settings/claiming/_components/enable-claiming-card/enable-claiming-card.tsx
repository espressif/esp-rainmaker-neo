/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { KeyRound } from "lucide-react";
import {
  Alert,
  SectionCard,
} from "@espressif/dashboard-ui-components/components";
import { hasCAKeyMismatch } from "../../_utils/claiming-config.utils";
import EnableClaimingForm from "../enable-claiming-form";
import type { EnableClaimingCardProps } from "./enable-claiming-card.props";

/** Shown while the claim stack is deployed but claiming is off: it serves no claims until a mode is set and the CA minted. */
export default function EnableClaimingCard({ claimingConfig }: EnableClaimingCardProps) {
  const { t } = useTranslation("claiming");

  return (
    <SectionCard
      icon={<KeyRound className="h-5 w-5" aria-hidden />}
      primaryText={t("enable.heading", "Enable assisted claiming")}
      secondaryText={t(
        "enable.secondaryText",
        "The claiming stack is deployed but claiming is off. Set the configuration below; enabling stores it and mints the claiming CA.",
      )}
      truncateSecondaryText={false}
      allowCollapse={false}
      color="silver"
      variant="outline"
      size="lg"
    >
      <div className="flex flex-col gap-5">
        {claimingConfig.ca_matches_key && (
          <Alert
            hideIcon
            type="info"
            variant="soft"
            description={t(
              "enable.caAlreadyMinted",
              "A claiming CA already exists and is kept, so the CA fields below do not change it. Subject and device validity apply to certificates issued from now on.",
            )}
          />
        )}
        <EnableClaimingForm
          storedConfig={claimingConfig.config}
          caKeyMismatch={hasCAKeyMismatch(claimingConfig)}
        />
      </div>
    </SectionCard>
  );
}
