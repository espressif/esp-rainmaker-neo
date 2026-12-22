/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

/** Attributes shared by the claiming CA and every device certificate it issues; empty ones are left out of the subject. */
export interface ClaimingSubject {
  country?: string
  state?: string
  locality?: string
  organization?: string
  organizational_unit?: string
  email?: string
}

/** The whole runtime claiming configuration. Saving replaces it wholesale; an empty `mode` means claiming is off, `max_nodes_per_claimant` is the quota in force (0 blocks new claims), and other zero or empty values fall back to the server defaults. */
export interface ClaimingConfig {
  mode: string
  max_nodes_per_claimant: number
  subject: ClaimingSubject
  ca_common_name: string
  ca_validity_years: number
  leaf_validity_years: number
}

/** PUT /v1/admin/claiming/config body; an omitted `max_nodes_per_claimant` is stored as the server default. */
export type ClaimingConfigRequest = Omit<ClaimingConfig, 'max_nodes_per_claimant'> & Partial<Pick<ClaimingConfig, 'max_nodes_per_claimant'>>

/** GET and PUT /v1/admin/claiming/config. */
export interface ClaimingConfigResponse {
  config: ClaimingConfig
  ca_minted: boolean
  /** False when no CA is minted, or when the CA was left by an earlier install and no device can be claimed against it. */
  ca_matches_key: boolean
}

/** POST /v1/admin/claiming/ca. `minted` is false when the CA already existed and was left alone. */
export interface MintClaimingCAResponse {
  minted: boolean
  common_name?: string
  ca_certificate?: string
}

export interface EnableClaimingVariables {
  config: ClaimingConfigRequest
  /** Replaces an existing CA; needed when the published CA no longer matches the signing key, as after a reinstall. */
  forceCA: boolean
}

/** One row of GET /v1/admin/claiming/quota-overrides. `user_name` is empty once the account is deleted. */
export interface QuotaOverride {
  user_id: string
  user_name: string
  max_nodes: number
  updated_at: number
}

export interface QuotaOverrideListResponse {
  overrides: QuotaOverride[]
  next_key?: string
}

/** Names the user by exactly one of `user_id` or `user_name`. */
export interface CreateQuotaOverrideRequest {
  user_id?: string
  user_name?: string
  max_nodes: number
}

export interface CreateQuotaOverrideResponse {
  user_id: string
}

export interface UpdateQuotaOverrideVariables {
  userId: string
  maxNodes: number
}

export interface UpdateQuotaOverrideResponse {
  max_nodes: number
  updated_at: number
}
