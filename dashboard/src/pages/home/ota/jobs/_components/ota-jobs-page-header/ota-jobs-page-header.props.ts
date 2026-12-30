/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { JobStatus, TargetSelection } from "@aws-sdk/client-iot";
import type { OtaJobSearchField } from "@/aws/services/ota.service";
import type { OtaJobsFilters } from "../../ota-jobs.props";

export interface OtaJobsSearchValue {
  id: OtaJobSearchField;
  value: string;
}

export interface OtaJobsPageHeaderProps {
  filters: OtaJobsFilters;
  onSearch: (query: OtaJobsSearchValue | null) => void;
  onStatusChange: (status: JobStatus | null) => void;
  onTargetSelectionChange: (targetSelection: TargetSelection | null) => void;
  onGroupChange: (groupName: string | undefined) => void;
  onClearAllFilters: () => void;
  onCreateClick: () => void;
}
