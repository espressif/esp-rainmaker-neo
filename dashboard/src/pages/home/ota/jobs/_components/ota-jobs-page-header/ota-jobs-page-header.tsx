/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useCallback, useMemo } from "react";
import { Plus } from "lucide-react";
import { useTranslation } from "react-i18next";
import {
  AdvancedSearchBox,
  Button,
  type SearchMeta,
} from "@espressif/dashboard-ui-components/components";
import type { OtaJobSearchField } from "@/aws/services/ota.service";
import { hasActiveOtaJobFilters } from "../../ota-jobs.props";
import { OtaJobsFiltersPanel } from "../ota-jobs-filters-panel";
import type {
  OtaJobsPageHeaderProps,
  OtaJobsSearchValue,
} from "./ota-jobs-page-header.props";

export function OtaJobsPageHeader({
  filters,
  onSearch,
  onStatusChange,
  onTargetSelectionChange,
  onGroupChange,
  onClearAllFilters,
  onCreateClick,
}: OtaJobsPageHeaderProps) {
  const { t } = useTranslation(["ota-jobs", "common"]);
  const hasActiveFilters = hasActiveOtaJobFilters(filters);

  const searchMeta: SearchMeta<OtaJobSearchField>[] = useMemo(
    () => [
      {
        id: "jobName",
        label: t("common:columns.nameId", "Name / ID"),
        type: "text",
        placeholder: t("search.jobName.placeholder", "Search by name or ID"),
      },
      {
        id: "nodeId",
        label: t("search.nodeId.label", "Node ID"),
        type: "text",
        placeholder: t("search.nodeId.placeholder", "Enter the full Node ID"),
      },
    ],
    [t],
  );

  const handleSearch = useCallback(
    (query: OtaJobsSearchValue) => onSearch(query.value ? query : null),
    [onSearch],
  );

  return (
    <div className="flex items-center justify-between gap-4 p-5 bg-accent/10 w-full">
      <div className="flex flex-wrap items-center gap-x-5 gap-y-3 min-w-0 flex-1">
        <div className="w-xs max-w-full shrink-0">
          <AdvancedSearchBox
            searchMeta={searchMeta}
            onSearch={handleSearch}
            searchOnEnter
          />
        </div>
        <OtaJobsFiltersPanel
          filters={filters}
          onStatusChange={onStatusChange}
          onTargetSelectionChange={onTargetSelectionChange}
          onGroupChange={onGroupChange}
        />
      </div>

      <div className="flex items-center gap-2 shrink-0">
        {hasActiveFilters ? (
          <Button
            type="button"
            variant="link"
            color="error"
            onClick={onClearAllFilters}
            fullWidth={false}
            className="text-sm font-normal"
            size="sm"
          >
            {t("common:clearAllFilters", "Clear all filters")}
          </Button>
        ) : null}

        <Button
          variant="default"
          fullWidth={false}
          startIcon={<Plus className="h-4 w-4" aria-hidden />}
          onClick={onCreateClick}
          size="sm"
        >
          {t("createOtaJobButton", "Create OTA Job")}
        </Button>
      </div>
    </div>
  );
}
