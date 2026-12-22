/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { QuotaOverride } from "@/api/claiming";

export interface QuotaOverrideFormDialogProps {
  /** The override to edit; omitted to add one. */
  quotaOverride?: QuotaOverride;
  onClose: () => void;
}
