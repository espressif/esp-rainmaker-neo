/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { buildApiGatewayUrl } from '@/lib/config'
import { sigv4Request } from '@/api/sigv4-client'
import type {
  ClaimingConfigRequest,
  ClaimingConfigResponse,
  CreateQuotaOverrideRequest,
  CreateQuotaOverrideResponse,
  QuotaOverride,
  QuotaOverrideListResponse,
  UpdateQuotaOverrideResponse,
  UpdateQuotaOverrideVariables,
  MintClaimingCAResponse,
} from './claiming.types'

const ENDPOINTS = {
  config: '/v1/admin/claiming/config',
  ca: '/v1/admin/claiming/ca',
  quotaOverrides: '/v1/admin/claiming/quota-overrides',
} as const

/** The largest page the list API serves; the table filters and pages client-side, so it reads every override in as few calls as possible. */
const LIST_PAGE_SIZE = 1000

function buildQuotaOverrideUrl(userId: string): string {
  return buildApiGatewayUrl(`${ENDPOINTS.quotaOverrides}/${encodeURIComponent(userId)}`)
}

function buildQuotaOverridesPageUrl(startKey: string | undefined): string {
  const url = new URL(buildApiGatewayUrl(ENDPOINTS.quotaOverrides))
  url.searchParams.set('page_size', String(LIST_PAGE_SIZE))
  if (startKey) {
    url.searchParams.set('start_key', startKey)
  }
  return url.toString()
}

/**
 * Assisted-claiming quota API functions.
 * Uses SigV4-signed requests (IAM auth) to the API Gateway.
 */
export const claimingApi = {
  getConfig: async (): Promise<ClaimingConfigResponse> => {
    return sigv4Request<ClaimingConfigResponse>({ method: 'GET', url: buildApiGatewayUrl(ENDPOINTS.config) })
  },

  setConfig: async (config: ClaimingConfigRequest): Promise<ClaimingConfigResponse> => {
    return sigv4Request<ClaimingConfigResponse>({ method: 'PUT', url: buildApiGatewayUrl(ENDPOINTS.config), body: config })
  },

  /** Mint-once: without `force` an existing CA is kept and reported unchanged. */
  mintCA: async (force: boolean): Promise<MintClaimingCAResponse> => {
    return sigv4Request<MintClaimingCAResponse>({ method: 'POST', url: buildApiGatewayUrl(ENDPOINTS.ca), body: { force } })
  },

  /** Follows next_key until the last page, so the caller always holds the whole table. */
  listAllQuotaOverrides: async (): Promise<QuotaOverride[]> => {
    const quotaOverrides: QuotaOverride[] = []
    let startKey: string | undefined
    do {
      const page = await sigv4Request<QuotaOverrideListResponse>({ method: 'GET', url: buildQuotaOverridesPageUrl(startKey) })
      quotaOverrides.push(...page.overrides)
      startKey = page.next_key
    } while (startKey)
    return quotaOverrides
  },

  createQuotaOverride: async (request: CreateQuotaOverrideRequest): Promise<CreateQuotaOverrideResponse> => {
    return sigv4Request<CreateQuotaOverrideResponse>({ method: 'POST', url: buildApiGatewayUrl(ENDPOINTS.quotaOverrides), body: request })
  },

  updateQuotaOverride: async ({ userId, maxNodes }: UpdateQuotaOverrideVariables): Promise<UpdateQuotaOverrideResponse> => {
    return sigv4Request<UpdateQuotaOverrideResponse>({ method: 'PATCH', url: buildQuotaOverrideUrl(userId), body: { max_nodes: maxNodes } })
  },

  deleteQuotaOverride: async (userId: string): Promise<void> => {
    await sigv4Request<unknown>({ method: 'DELETE', url: buildQuotaOverrideUrl(userId) })
  },
}
