/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ClaimingMessage } from "../../../../_utils/claiming-config.utils";

export interface EnableClaimingErrorProps {
  error: ClaimingMessage;
  isSubmitting: boolean;
  onReplaceCA: () => Promise<void>;
}
