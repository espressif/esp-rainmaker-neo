/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { QuotaOverride } from "@/api/claiming";
import type { ClaimingMessage } from "../../_utils/claiming-config.utils";

export interface QuotaOverridesMainContentProps {
  /** Every override, already read across all API pages. */
  quotaOverrides: QuotaOverride[];
  isLoading: boolean;
  error: Error | null;
  /** The row whose delete is in flight. */
  deletingUserId: string | null;
  /** The last delete failure, shown above the table. */
  deleteError: ClaimingMessage | null;
  onEdit: (quotaOverride: QuotaOverride) => void;
  onDelete: (userId: string) => void;
  onCancelDelete: () => void;
}
