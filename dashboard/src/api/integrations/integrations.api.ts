/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { buildApiGatewayUrl } from '@/lib/config'
import { sigv4Request } from '@/api/sigv4-client'
import type {
  AlexaConfigGetResponse, AlexaConfigRequest, AlexaConfigResponse,
  AlexaAutoConfigurationRequest, AlexaAutoConfigurationResponse,
  AlexaLwaConnectionRequest, AlexaLwaConnectionResponse,
  GvaConfigGetResponse, GvaConfigRequest, GvaConfigResponse, GvaConfigDeleteResponse,
  SmartThingsConfigGetResponse, SmartThingsConfigRequest, SmartThingsConfigResponse,
  SmartThingsConfigDeleteResponse,
  PushIntegrationType, PushIntegrationRequest, ListIntegrationsResponse,
  RegisterIntegrationResponse, IntegrationStatusResponse,
} from './integrations.types'

const ENDPOINTS = {
  alexaConfig: '/v1/admin/integrations/alexa/configuration',
  alexaAutoConfiguration: '/v1/admin/integrations/alexa/auto-configuration',
  alexaLwaConnection: '/v1/admin/integrations/alexa/lwa-connection',
  gvaConfig: '/v1/admin/integrations/gva/configuration',
  smartthingsConfig: '/v1/admin/integrations/smartthings/configuration',
} as const

/**
 * Integrations API functions
 * Uses SigV4-signed requests (IAM auth) to the API Gateway.
 */
export const integrationsApi = {
  getAlexaConfig: async (): Promise<AlexaConfigGetResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.alexaConfig)
    return sigv4Request<AlexaConfigGetResponse>({ method: 'GET', url })
  },

  configureAlexa: async (data: AlexaConfigRequest): Promise<AlexaConfigResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.alexaConfig)
    return sigv4Request<AlexaConfigResponse>({ method: 'POST', url, body: data })
  },

  createAlexaAutoConfiguration: async (data: AlexaAutoConfigurationRequest): Promise<AlexaAutoConfigurationResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.alexaAutoConfiguration)
    return sigv4Request<AlexaAutoConfigurationResponse>({ method: 'POST', url, body: data })
  },

  connectAlexaLwa: async (data: AlexaLwaConnectionRequest): Promise<AlexaLwaConnectionResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.alexaLwaConnection)
    return sigv4Request<AlexaLwaConnectionResponse>({ method: 'PUT', url, body: data })
  },

  disconnectAlexaLwa: async (): Promise<void> => {
    const url = buildApiGatewayUrl(ENDPOINTS.alexaLwaConnection)
    await sigv4Request<unknown>({ method: 'DELETE', url })
  },

  getGvaConfig: async (): Promise<GvaConfigGetResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.gvaConfig)
    return sigv4Request<GvaConfigGetResponse>({ method: 'GET', url })
  },

  configureGva: async (data: GvaConfigRequest): Promise<GvaConfigResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.gvaConfig)
    return sigv4Request<GvaConfigResponse>({ method: 'POST', url, body: data })
  },

  deleteGvaConfig: async (): Promise<GvaConfigDeleteResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.gvaConfig)
    return sigv4Request<GvaConfigDeleteResponse>({ method: 'DELETE', url })
  },

  getSmartThingsConfig: async (): Promise<SmartThingsConfigGetResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.smartthingsConfig)
    return sigv4Request<SmartThingsConfigGetResponse>({ method: 'GET', url })
  },

  configureSmartThings: async (data: SmartThingsConfigRequest): Promise<SmartThingsConfigResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.smartthingsConfig)
    return sigv4Request<SmartThingsConfigResponse>({ method: 'POST', url, body: data })
  },

  deleteSmartThingsConfig: async (): Promise<SmartThingsConfigDeleteResponse> => {
    const url = buildApiGatewayUrl(ENDPOINTS.smartthingsConfig)
    return sigv4Request<SmartThingsConfigDeleteResponse>({ method: 'DELETE', url })
  },
} as const

const INTEGRATIONS_PATH = '/v1/admin/integrations'

/**
 * Push integrations API functions (APNS / APNS_SANDBOX / GCM).
 * Uses SigV4-signed requests (IAM auth) to the API Gateway.
 */
export const pushIntegrationsApi = {
  list: async (): Promise<ListIntegrationsResponse> => {
    return sigv4Request<ListIntegrationsResponse>({ method: 'GET', url: buildApiGatewayUrl(INTEGRATIONS_PATH) })
  },

  register: async (integrationType: PushIntegrationType, data: PushIntegrationRequest): Promise<RegisterIntegrationResponse> => {
    return sigv4Request<RegisterIntegrationResponse>({
      method: 'POST',
      url: buildApiGatewayUrl(`${INTEGRATIONS_PATH}?integration_type=${integrationType}`),
      body: data,
    })
  },

  update: async (integrationId: string, data: PushIntegrationRequest): Promise<IntegrationStatusResponse> => {
    return sigv4Request<IntegrationStatusResponse>({
      method: 'PUT',
      url: buildApiGatewayUrl(`${INTEGRATIONS_PATH}/${encodeURIComponent(integrationId)}`),
      body: data,
    })
  },

  remove: async (integrationId: string): Promise<IntegrationStatusResponse> => {
    return sigv4Request<IntegrationStatusResponse>({
      method: 'DELETE',
      url: buildApiGatewayUrl(`${INTEGRATIONS_PATH}/${encodeURIComponent(integrationId)}`),
    })
  },
} as const
