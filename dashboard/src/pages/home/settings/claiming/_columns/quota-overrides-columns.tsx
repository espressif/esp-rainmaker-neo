/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ColumnDef } from "@tanstack/react-table";
import type { TFunction } from "i18next";
import type { QuotaOverride } from "@/api/claiming";
import QuotaOverrideRowActions from "../_components/quota-override-row-actions";

export interface QuotaOverridesColumnsArgs {
  t: TFunction<["claiming", "common"]>;
  deletingUserId: string | null;
  onEdit: (quotaOverride: QuotaOverride) => void;
  onDelete: (userId: string) => void;
  onCancelDelete: () => void;
}

export function getQuotaOverridesColumns({
  t,
  deletingUserId,
  onEdit,
  onDelete,
  onCancelDelete,
}: QuotaOverridesColumnsArgs): ColumnDef<QuotaOverride>[] {
  return [
    {
      id: "userId",
      accessorKey: "user_id",
      header: t("overrides.columns.userId", "User ID"),
      enableHiding: false,
      cell: ({ row }) => <span className="font-mono">{row.original.user_id}</span>,
    },
    {
      id: "userName",
      accessorKey: "user_name",
      header: t("overrides.columns.userName", "User name"),
      cell: ({ row }) =>
        row.original.user_name || (
          <span className="text-muted-foreground">
            {t("overrides.deletedUser", "Account deleted")}
          </span>
        ),
    },
    {
      id: "maxNodes",
      accessorKey: "max_nodes",
      header: t("overrides.columns.maxNodes", "Quota"),
    },
    {
      id: "actions",
      enableHiding: false,
      header: () => (
        <div className="text-right">{t("overrides.columns.actions", "Actions")}</div>
      ),
      cell: ({ row }) => (
        <QuotaOverrideRowActions
          quotaOverride={row.original}
          isDeleting={deletingUserId === row.original.user_id}
          onEdit={() => onEdit(row.original)}
          onDelete={() => onDelete(row.original.user_id)}
          onCancelDelete={onCancelDelete}
        />
      ),
    },
  ];
}
