/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

/**
 * Shared Cognito Identity Provider client for admin authentication.
 * Admins authenticate directly against the admin AWS Cognito user pool
 * (public SPA app client — no secret, so no SECRET_HASH is required).
 */

import { CognitoIdentityProviderClient } from '@aws-sdk/client-cognito-identity-provider'
import { getAwsRegion } from '../config'

const clients = new Map<string, CognitoIdentityProviderClient>()

/** Built on first use, not at import: the region comes from the runtime config, which is fetched after this module loads. */
function clientFor(keepAlive: boolean): CognitoIdentityProviderClient {
  const region = getAwsRegion()
  const key = `${region}:${keepAlive}`
  let client = clients.get(key)
  if (!client) {
    // No automatic retries. Cognito auth sessions are single-use, so an SDK retry of a
    // challenge call can never succeed — it reports "session can only be used once"
    // (NotAuthorizedException) and masks the real failure; the SDK even classifies
    // Cognito's LimitExceededException as retryable throttling, turning a rate limit
    // into that misleading error. Every caller has its own retry story anyway: the
    // interactive flows retry via the user, the session keeper via its own backoff.
    client = new CognitoIdentityProviderClient({ region, maxAttempts: 1, requestHandler: { keepAlive } })
    clients.set(key, client)
  }
  return client
}

export function getCognitoClient(): CognitoIdentityProviderClient {
  return clientFor(false)
}

/** Client whose requests the browser completes even after the page unloads (fetch `keepalive`), for calls that must not be cancelled by a closing tab. */
export function getCognitoKeepAliveClient(): CognitoIdentityProviderClient {
  return clientFor(true)
}
