/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useCallback, useMemo } from "react";
import { useSetState } from "react-use";
import type { QuotaOverride } from "@/api/claiming";
import {
  clampPageIndex,
  filterQuotaOverrides,
  pageCountOf,
  slicePage,
  sortQuotaOverrides,
  type QuotaOverrideSearch,
} from "../_utils/quota-overrides.utils";

export const QUOTA_OVERRIDES_PAGE_SIZE_OPTIONS = [10, 20, 50, 100] as const;
export const DEFAULT_QUOTA_OVERRIDES_PAGE_SIZE = 20;

interface QuotaOverridesTableState {
  search: QuotaOverrideSearch;
  pageIndex: number;
  pageSize: number;
}

const INITIAL_STATE: QuotaOverridesTableState = {
  search: { field: "user_id", value: "" },
  pageIndex: 0,
  pageSize: DEFAULT_QUOTA_OVERRIDES_PAGE_SIZE,
};

/** Search, ordering and paging over the full override list, all client-side. */
export function useQuotaOverridesTable(quotaOverrides: QuotaOverride[]) {
  const [state, setState] = useSetState<QuotaOverridesTableState>(INITIAL_STATE);

  const filteredRows = useMemo(
    () => filterQuotaOverrides(sortQuotaOverrides(quotaOverrides), state.search),
    [quotaOverrides, state.search],
  );

  // Derived rather than stored, so a delete or refetch that shortens the list never strands the view on an empty page.
  const pageIndex = clampPageIndex(state.pageIndex, filteredRows.length, state.pageSize);
  const pageCount = pageCountOf(filteredRows.length, state.pageSize);

  const rows = useMemo(
    () => slicePage(filteredRows, pageIndex, state.pageSize),
    [filteredRows, pageIndex, state.pageSize],
  );

  const onSearch = useCallback(
    (search: QuotaOverrideSearch) => setState({ search, pageIndex: 0 }),
    [setState],
  );

  const onNextPage = useCallback(
    () => setState({ pageIndex: Math.min(pageIndex + 1, pageCount - 1) }),
    [pageCount, pageIndex, setState],
  );

  const onPrevPage = useCallback(
    () => setState({ pageIndex: Math.max(pageIndex - 1, 0) }),
    [pageIndex, setState],
  );

  const onPageSizeChange = useCallback(
    (pageSize: number) => setState({ pageSize, pageIndex: 0 }),
    [setState],
  );

  return {
    rows,
    hasActiveSearch: state.search.value.trim().length > 0,
    pageIndex,
    pageSize: state.pageSize,
    hasNextPage: pageIndex < pageCount - 1,
    hasPrevPage: pageIndex > 0,
    onSearch,
    onNextPage,
    onPrevPage,
    onPageSizeChange,
  };
}
