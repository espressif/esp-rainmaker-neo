/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

/**
 * Assisted-claiming API module exports
 */

export type {
  ClaimingSubject,
  ClaimingConfig,
  ClaimingConfigRequest,
  ClaimingConfigResponse,
  MintClaimingCAResponse,
  EnableClaimingVariables,
  QuotaOverride,
  QuotaOverrideListResponse,
  CreateQuotaOverrideRequest,
  CreateQuotaOverrideResponse,
  UpdateQuotaOverrideVariables,
  UpdateQuotaOverrideResponse,
} from './claiming.types'

export { claimingApi } from './claiming.api'

export {
  claimingKeys,
  claimingQueries,
  useClaimingConfig,
  useEnableClaiming,
  useQuotaOverrides,
  useCreateQuotaOverride,
  useUpdateQuotaOverride,
  useDeleteQuotaOverride,
} from './claiming.queries'
