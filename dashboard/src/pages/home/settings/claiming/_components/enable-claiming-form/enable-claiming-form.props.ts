/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ClaimingConfig } from "@/api/claiming";

export interface EnableClaimingFormProps {
  /** The configuration on record, which the form starts from because saving replaces it whole. */
  storedConfig: ClaimingConfig;
  /** The published CA was not minted by the signing key, so the form opens on the Replace CA error. */
  caKeyMismatch: boolean;
}
