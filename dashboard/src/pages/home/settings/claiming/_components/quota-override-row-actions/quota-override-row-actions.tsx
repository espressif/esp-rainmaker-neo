/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { Pencil, Trash2 } from "lucide-react";
import {
  Button,
  ConfirmationDialog,
} from "@espressif/dashboard-ui-components/components";
import type { QuotaOverrideRowActionsProps } from "./quota-override-row-actions.props";

export default function QuotaOverrideRowActions({
  quotaOverride,
  isDeleting,
  onEdit,
  onDelete,
  onCancelDelete,
}: QuotaOverrideRowActionsProps) {
  const { t } = useTranslation(["claiming", "common"]);
  const user = quotaOverride.user_name || quotaOverride.user_id;

  return (
    <div className="flex items-center justify-end gap-2">
      <Button
        type="button"
        size="icon"
        variant="ghost"
        color="gray"
        fullWidth={false}
        disabled={isDeleting}
        tooltip={t("edit.tooltip", "Edit quota")}
        aria-label={t("edit.tooltip", "Edit quota")}
        onClick={onEdit}
      >
        <Pencil className="h-4 w-4" aria-hidden />
      </Button>

      <ConfirmationDialog
        title={t("delete.title", "Remove quota override")}
        description={t(
          "delete.description",
          "{{user}} will go back to the default claim quota. Nodes already claimed stay with them.",
          { user },
        )}
        confirmButtonText={t("common:actions.remove", "Remove")}
        cancelButtonText={t("common:actions.cancel", "Cancel")}
        isLoading={isDeleting}
        onConfirm={onDelete}
        onCancel={onCancelDelete}
      >
        <Button
          type="button"
          size="icon"
          variant="ghost"
          color="error"
          fullWidth={false}
          loading={isDeleting}
          tooltip={t("delete.tooltip", "Remove override")}
          aria-label={t("delete.tooltip", "Remove override")}
        >
          <Trash2 className="h-4 w-4" aria-hidden />
        </Button>
      </ConfirmationDialog>
    </div>
  );
}
