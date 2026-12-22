/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

/**
 * Runtime application configuration.
 *
 * Every value comes from the published client-outputs document, fetched at
 * startup (see `@/api/config`) and cached in `@/stores/config.store` — the
 * single source of truth these getters read from. The getters stay synchronous
 * and imperative so non-React callers (axios interceptors, SigV4 signing, AWS
 * SDK clients) can read config at call time.
 */

import { useConfigStore } from '@/stores/config.store'

export interface RuntimeConfig {
  API_GATEWAY_URL?: string
  ESP_USER_API_URL?: string
  COGNITO_USER_POOL_ID?: string
  COGNITO_CLIENT_ID?: string
  REGION?: string
  IOT_ENDPOINT?: string
  OTA_S3_BUCKET?: string
  OTA_SERVICE_ROLE_ARN?: string
  CREDENTIAL_PROVIDER_ENDPOINT?: string
  FILES_BUCKET_NAME?: string
  /** Admin Cognito OAuth client id; espuser-base `EspAdminUserPoolClientId`. */
  OIDC_CLIENT_ID?: string
  /** OAuth authorization endpoint; espuser-base `EspUserAuthorizeUrl`. */
  AUTHORIZE_URL?: string
  /** OAuth token endpoint; espuser-base `EspUserTokenUrl`. */
  TOKEN_URL?: string
  /** Each assistant's own OAuth client; `EspAlexaClientId`, `EspGvaClientId`, `EspSmartThingsClientId` of its stack. */
  ALEXA_CLIENT_ID?: string
  GVA_CLIENT_ID?: string
  SMARTTHINGS_CLIENT_ID?: string
  /** Google voice assistant fulfillment endpoint; rmng-gva-core `GVAFulfillmentUrl`. */
  GVA_FULFILLMENT_URL?: string
  /** Whether the optional `rmng-gva-core` stack is deployed. */
  GVA_ENABLED?: boolean
  /** Whether the Alexa configuration stack (`rmng-alexa-cfg-core`) is deployed. */
  ALEXA_ENABLED?: boolean
  /** Whether the SmartThings configuration stack (`rmng-st-cfg-core`) is deployed. */
  SMARTTHINGS_ENABLED?: boolean
  /** Alexa skill endpoint ARN per Alexa region; the per-region `rmng-alexa-core` stacks. */
  ALEXA_SKILL_ARNS?: Record<string, string>
  /** Whether the optional `rmng-bridge-core` stack is deployed. */
  BRIDGE_ENABLED?: boolean
  /** Whether the optional `rmng-controller-base` stack, which owns the controller IoT policy, is deployed. */
  CONTROLLER_ENABLED?: boolean
  /** Whether the optional `rmng-claim-core` stack, which serves assisted claiming and its admin API, is deployed. Claiming itself stays off until an admin enables it at runtime. */
  CLAIMING_DEPLOYED?: boolean
  /** URL of the published client-outputs document this config was fetched from. */
  SERVER_URL?: string
}

function fromConfig(key: keyof RuntimeConfig): string | undefined {
  const value = useConfigStore.getState().config?.[key]
  return typeof value === 'string' && value.length > 0 ? value : undefined
}

/**
 * The OAuth authorization endpoint. A voice assistant's account linking is pointed at it, so the
 * settings pages surface it verbatim. It answers a signed request carrying a client and redirect
 * URI — it is a value to configure, not a page to open.
 */
export function getAuthorizeUrl(): string {
  return fromConfig('AUTHORIZE_URL') ?? ''
}

/** The OAuth token endpoint, the other half of a voice assistant's account linking config. */
export function getTokenUrl(): string {
  return fromConfig('TOKEN_URL') ?? ''
}

const VOICE_ASSISTANT_CLIENT_KEYS = {
  alexa: 'ALEXA_CLIENT_ID',
  gva: 'GVA_CLIENT_ID',
  smartthings: 'SMARTTHINGS_CLIENT_ID',
} as const satisfies Record<string, keyof RuntimeConfig>

/**
 * The OAuth client an assistant authenticates as. It is a confidential client, but only its id
 * lives here — the client-outputs document is served anonymously readable, so the matching
 * secret is fetched from the authenticated admin API instead.
 */
export function getVoiceAssistantClientId(assistant: keyof typeof VOICE_ASSISTANT_CLIENT_KEYS): string {
  return fromConfig(VOICE_ASSISTANT_CLIENT_KEYS[assistant]) ?? ''
}

/** The endpoint Google's Home Graph delivers voice intents to. */
export function getGvaFulfillmentUrl(): string {
  return fromConfig('GVA_FULFILLMENT_URL') ?? ''
}

/**
 * The skill endpoint ARN per Alexa region, keyed by the AWS region that Alexa region maps to. A
 * Smart Home skill is configured with one endpoint per region it serves, so all of them are
 * surfaced rather than a single default.
 */
export function getAlexaSkillArns(): Record<string, string> {
  const value = useConfigStore.getState().config?.ALEXA_SKILL_ARNS
  return value && typeof value === 'object' ? value : {}
}

/** Whether the Alexa configuration stack (`rmng-alexa-cfg-core`) is deployed, i.e. the integration is available. */
export function isAlexaEnabled(): boolean {
  return useConfigStore.getState().config?.ALEXA_ENABLED === true
}

/** Whether the Google Home stack (`rmng-gva-core`) is deployed, i.e. the integration is available. */
export function isGvaEnabled(): boolean {
  return useConfigStore.getState().config?.GVA_ENABLED === true
}

/** Whether the SmartThings configuration stack (`rmng-st-cfg-core`) is deployed, i.e. the integration is available. */
export function isSmartThingsEnabled(): boolean {
  return useConfigStore.getState().config?.SMARTTHINGS_ENABLED === true
}

/** Whether the optional bridge stack (`rmng-bridge-core`) is deployed, i.e. the bridge capability is available. */
export function isBridgeEnabled(): boolean {
  return useConfigStore.getState().config?.BRIDGE_ENABLED === true
}

/** Whether the optional controller stack (`rmng-controller-base`) is deployed, i.e. the controller capability is available. */
export function isControllerEnabled(): boolean {
  return useConfigStore.getState().config?.CONTROLLER_ENABLED === true
}

/** Whether the optional assisted-claiming stack (`rmng-claim-core`) is deployed, i.e. the claiming admin API is available. Whether claiming is on is runtime state read from that API. */
export function isClaimingDeployed(): boolean {
  return useConfigStore.getState().config?.CLAIMING_DEPLOYED === true
}

/** Get ESP User API base URL. */
export function getEspUserApiUrl(): string {
  return fromConfig('ESP_USER_API_URL') ?? ''
}

/** Get API Gateway base URL. */
export function getApiGatewayUrl(): string {
  return fromConfig('API_GATEWAY_URL') ?? ''
}

/** The API Gateway URL of path: "/v1/admin/x" -> "https://api.example.com/v1/admin/x". Throws when the base URL is not configured yet. */
export function buildApiGatewayUrl(path: string): string {
  const baseUrl = getApiGatewayUrl()
  if (!baseUrl) {
    throw new Error('API Gateway URL is not configured')
  }
  return `${baseUrl.replace(/\/$/, '')}${path}`
}

/** Get AWS region (defaults to us-east-1 before config resolves). */
export function getAwsRegion(): string {
  return fromConfig('REGION') ?? 'us-east-1'
}

/** Admin Cognito user pool id. */
export function getCognitoUserPoolId(): string {
  return fromConfig('COGNITO_USER_POOL_ID') ?? ''
}

/** Admin Cognito app client id. */
export function getCognitoClientId(): string {
  return fromConfig('COGNITO_CLIENT_ID') ?? ''
}

/** Get IoT Data-ATS endpoint hostname. */
export function getIotEndpoint(): string {
  return fromConfig('IOT_ENDPOINT') ?? ''
}

/** Get OTA S3 bucket name. */
export function getOtaS3Bucket(): string {
  return fromConfig('OTA_S3_BUCKET') ?? ''
}

/** Get OTA service role ARN (used by AWS IoT to access S3 firmware and create jobs). */
export function getOtaServiceRoleArn(): string {
  return fromConfig('OTA_SERVICE_ROLE_ARN') ?? ''
}

// Hostname devices hit to obtain temporary AWS credentials via X.509 mTLS (rmng-files feature).
export function getCredentialProviderEndpoint(): string {
  return fromConfig('CREDENTIAL_PROVIDER_ENDPOINT') ?? ''
}

// Same physical bucket as OTA_S3_BUCKET today, but kept separate so the two can diverge without touching call sites.
export function getFilesBucket(): string {
  return fromConfig('FILES_BUCKET_NAME') ?? ''
}

/** URL of the published client-outputs document (dev: `VITE_SERVER_URL`; prod: `/config.json`). */
export function getServerUrl(): string {
  return fromConfig('SERVER_URL') ?? ''
}
