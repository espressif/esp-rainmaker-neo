/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { QuotaOverride } from "@/api/claiming";

export interface QuotaOverrideRowActionsProps {
  quotaOverride: QuotaOverride;
  isDeleting: boolean;
  onEdit: () => void;
  onDelete: () => void;
  onCancelDelete: () => void;
}
