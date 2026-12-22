/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { queryOptions, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { claimingApi } from './claiming.api'
import type {
  ClaimingConfigResponse,
  EnableClaimingVariables,
  MintClaimingCAResponse,
  CreateQuotaOverrideRequest,
  CreateQuotaOverrideResponse,
  QuotaOverride,
  UpdateQuotaOverrideResponse,
  UpdateQuotaOverrideVariables,
} from './claiming.types'

const CLAIMING_STALE_TIME_MS = 30 * 1000

/**
 * Query key factory for the assisted-claiming domain
 */
export const claimingKeys = {
  all: ['claiming'] as const,
  config: () => [...claimingKeys.all, 'config'] as const,
  quotaOverrides: () => [...claimingKeys.all, 'quota-overrides'] as const,
}

/**
 * Query options factory for the assisted-claiming domain
 */
export const claimingQueries = {
  config: () =>
    queryOptions<ClaimingConfigResponse, Error>({
      queryKey: claimingKeys.config(),
      queryFn: claimingApi.getConfig,
      staleTime: CLAIMING_STALE_TIME_MS,
      retry: 1,
    }),
  quotaOverrides: () =>
    queryOptions<QuotaOverride[], Error>({
      queryKey: claimingKeys.quotaOverrides(),
      queryFn: claimingApi.listAllQuotaOverrides,
      staleTime: CLAIMING_STALE_TIME_MS,
      retry: 1,
    }),
}

/** The stored claiming configuration and whether the CA exists. */
export function useClaimingConfig() {
  return useQuery(claimingQueries.config())
}

/** Stores the configuration, then mints the CA: claiming is on only once both are done. Re-running is safe, since minting keeps an existing CA unless forced. */
export function useEnableClaiming() {
  const queryClient = useQueryClient()

  return useMutation<MintClaimingCAResponse, Error, EnableClaimingVariables>({
    mutationFn: async ({ config, forceCA }) => {
      await claimingApi.setConfig(config)
      return claimingApi.mintCA(forceCA)
    },
    onSuccess: () => {
      return queryClient.invalidateQueries({ queryKey: claimingKeys.all })
    },
  })
}

/** Every per-user quota override, read across all pages. */
export function useQuotaOverrides() {
  return useQuery(claimingQueries.quotaOverrides())
}

export function useCreateQuotaOverride() {
  const queryClient = useQueryClient()

  return useMutation<CreateQuotaOverrideResponse, Error, CreateQuotaOverrideRequest>({
    mutationFn: claimingApi.createQuotaOverride,
    onSettled: () => {
      return queryClient.invalidateQueries({ queryKey: claimingKeys.quotaOverrides() })
    },
  })
}

export function useUpdateQuotaOverride() {
  const queryClient = useQueryClient()

  return useMutation<UpdateQuotaOverrideResponse, Error, UpdateQuotaOverrideVariables>({
    mutationFn: claimingApi.updateQuotaOverride,
    onSettled: () => {
      return queryClient.invalidateQueries({ queryKey: claimingKeys.quotaOverrides() })
    },
  })
}

export function useDeleteQuotaOverride() {
  const queryClient = useQueryClient()

  return useMutation<void, Error, string>({
    mutationFn: claimingApi.deleteQuotaOverride,
    onSettled: () => {
      return queryClient.invalidateQueries({ queryKey: claimingKeys.quotaOverrides() })
    },
  })
}
