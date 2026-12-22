/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@espressif/dashboard-ui-components/components";
import QuotaOverrideForm from "../quota-override-form";
import type { QuotaOverrideFormDialogProps } from "./quota-override-form-dialog.props";

/** Modal host for the quota form: header and open state only. */
export default function QuotaOverrideFormDialog({
  quotaOverride,
  onClose,
}: QuotaOverrideFormDialogProps) {
  const { t } = useTranslation("claiming");
  const isEdit = quotaOverride !== undefined;

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>
            {isEdit
              ? t("form.editTitle", "Edit claim quota")
              : t("form.createTitle", "Add quota override")}
          </DialogTitle>
          <DialogDescription>
            {isEdit
              ? t("form.editDescription", "Change how many nodes this user can claim.")
              : t("form.createDescription", "Set a claim quota for one user that replaces the default.")}
          </DialogDescription>
        </DialogHeader>

        <QuotaOverrideForm
          quotaOverride={quotaOverride}
          onCancel={onClose}
          onSuccess={onClose}
        />
      </DialogContent>
    </Dialog>
  );
}
