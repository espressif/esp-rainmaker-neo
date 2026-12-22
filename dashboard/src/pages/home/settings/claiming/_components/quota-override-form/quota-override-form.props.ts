/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { QuotaOverride } from "@/api/claiming";

export interface QuotaOverrideFormProps {
  /** The override to edit; omitted to add one for a new user. */
  quotaOverride?: QuotaOverride;
  /** The host decides what closing means; the form never touches its container. */
  onCancel?: () => void;
  onSuccess?: () => void;
}
