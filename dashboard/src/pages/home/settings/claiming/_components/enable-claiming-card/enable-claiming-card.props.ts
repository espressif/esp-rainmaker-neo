/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ClaimingConfigResponse } from "@/api/claiming";

export interface EnableClaimingCardProps {
  claimingConfig: ClaimingConfigResponse;
}
