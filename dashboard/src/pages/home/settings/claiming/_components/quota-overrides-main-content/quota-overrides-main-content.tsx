/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import {
  AdvancedSearchBox,
  Alert,
  DataTable,
  TableSkeleton,
  type SearchMeta,
} from "@espressif/dashboard-ui-components/components";
import {
  QUOTA_OVERRIDES_PAGE_SIZE_OPTIONS,
  useQuotaOverridesTable,
} from "../../_hooks/use-quota-overrides-table";
import { getQuotaOverridesColumns } from "../../_columns/quota-overrides-columns";
import type { QuotaOverrideSearchField } from "../../_utils/quota-overrides.utils";
import type { QuotaOverridesMainContentProps } from "./quota-overrides-main-content.props";

export default function QuotaOverridesMainContent({
  quotaOverrides,
  isLoading,
  error,
  deletingUserId,
  deleteError,
  onEdit,
  onDelete,
  onCancelDelete,
}: QuotaOverridesMainContentProps) {
  const { t } = useTranslation(["claiming", "common"]);
  const table = useQuotaOverridesTable(quotaOverrides);

  const searchMeta = useMemo<SearchMeta<QuotaOverrideSearchField>[]>(
    () => [
      {
        id: "user_id",
        label: t("overrides.columns.userId", "User ID"),
        type: "text",
        placeholder: t("overrides.search.userIdPlaceholder", "Search by user ID"),
      },
      {
        id: "user_name",
        label: t("overrides.columns.userName", "User name"),
        type: "text",
        placeholder: t("overrides.search.userNamePlaceholder", "Search by email or phone number"),
      },
      {
        id: "max_nodes",
        label: t("overrides.columns.maxNodes", "Quota"),
        type: "number",
        placeholder: t("overrides.search.maxNodesPlaceholder", "Exact quota, e.g. 10"),
      },
    ],
    [t],
  );

  const columns = useMemo(
    () => getQuotaOverridesColumns({ t, deletingUserId, onEdit, onDelete, onCancelDelete }),
    [deletingUserId, onCancelDelete, onDelete, onEdit, t],
  );

  if (isLoading) {
    return <TableSkeleton totalRows={5} totalColumns={4} showBorder />;
  }

  if (error) {
    return (
      <Alert
        hideIcon
        type="error"
        variant="soft"
        description={t("overrides.fetchError", "Failed to load quota overrides.")}
      />
    );
  }

  return (
    <div className="flex flex-col gap-3">
      <AdvancedSearchBox<QuotaOverrideSearchField>
        searchMeta={searchMeta}
        onSearch={({ id, value }) => table.onSearch({ field: id, value })}
        className="sm:max-w-md"
      />

      {deleteError && (
        <Alert hideIcon type="error" variant="soft" description={t(deleteError.labelKey, deleteError.fallback)} />
      )}

      <DataTable
        columns={columns}
        data={table.rows}
        pageIndex={table.pageIndex}
        hasNextPage={table.hasNextPage}
        hasPrevPage={table.hasPrevPage}
        onNextPage={table.onNextPage}
        onPrevPage={table.onPrevPage}
        pageSize={table.pageSize}
        onPageSizeChange={table.onPageSizeChange}
        pageSizeOptions={QUOTA_OVERRIDES_PAGE_SIZE_OPTIONS}
        showBorder
        showColumnVisibilitySelector={false}
        noResultsHeading={
          table.hasActiveSearch
            ? t("overrides.noMatchesHeading", "No matching overrides")
            : t("overrides.emptyHeading", "No quota overrides yet")
        }
        noResultsDescription={
          table.hasActiveSearch
            ? t("overrides.noMatchesDescription", "Try a different search term or field.")
            : t("overrides.emptyDescription", "Every user gets the default quota. Add an override to change it for one user.")
        }
        pageLabel={t("common:dataTable.page", "Page {{current}}", {
          current: table.pageIndex + 1,
        })}
        previousLabel={t("common:dataTable.previous", "Previous")}
        nextLabel={t("common:dataTable.next", "Next")}
        pageSizeOptionLabel={(size) =>
          `${size} ${t("common:dataTable.rowsPerPage", "rows per page")}`
        }
      />
    </div>
  );
}
