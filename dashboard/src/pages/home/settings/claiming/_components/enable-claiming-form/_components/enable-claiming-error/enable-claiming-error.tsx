/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { RefreshCw } from "lucide-react";
import {
  Alert,
  Button,
  ConfirmationDialog,
} from "@espressif/dashboard-ui-components/components";
import { CA_KEY_MISMATCH_ERROR } from "../../../../_utils/claiming-config.utils";
import type { EnableClaimingErrorProps } from "./enable-claiming-error.props";

const NOOP = () => undefined;

/** The enable failure; a CA left over from an earlier install can only be fixed by replacing it, so that case carries the action. */
export default function EnableClaimingError({
  error,
  isSubmitting,
  onReplaceCA,
}: EnableClaimingErrorProps) {
  const { t } = useTranslation(["claiming", "common"]);

  return (
    <div className="flex flex-col gap-3">
      <Alert hideIcon type="error" variant="soft" description={t(error.labelKey, error.fallback)} />

      {error.labelKey === CA_KEY_MISMATCH_ERROR.labelKey && (
        <ConfirmationDialog
          title={t("enable.replaceCA.title", "Replace the claiming CA")}
          description={t(
            "enable.replaceCA.description",
            "A new CA is minted from the current signing key and published. Device certificates issued by the old CA no longer chain to the published one.",
          )}
          confirmButtonText={t("enable.replaceCA.confirm", "Replace CA")}
          cancelButtonText={t("common:actions.cancel", "Cancel")}
          isLoading={isSubmitting}
          onConfirm={onReplaceCA}
          onCancel={NOOP}
        >
          <Button
            type="button"
            variant="outline"
            color="error"
            fullWidth={false}
            loading={isSubmitting}
            startIcon={<RefreshCw className="h-4 w-4" aria-hidden />}
          >
            {t("enable.replaceCA.button", "Replace CA and enable")}
          </Button>
        </ConfirmationDialog>
      )}
    </div>
  );
}
