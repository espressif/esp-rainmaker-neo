/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { RevokeTokenCommand } from '@aws-sdk/client-cognito-identity-provider'
import { checkAuthStatus, logout, refreshTokens } from './auth'
import { AUTH_STORAGE_KEYS, LOGOUT_REVOKE_TIMEOUT_MS } from './auth.constants'
import { useAuthStore } from '../../stores/auth.store'

/**
 * In-memory Web Storage, installed before any import runs: the persisted Zustand
 * stores that `auth.ts` pulls in read their storage at module load.
 */
const { send, keepAliveSend, backing } = vi.hoisted(() => {
  const backing = new Map<string, string>()
  const storage = {
    getItem: (key: string) => backing.get(key) ?? null,
    setItem: (key: string, value: string) => void backing.set(key, value),
    removeItem: (key: string) => void backing.delete(key),
  }
  vi.stubGlobal('localStorage', storage)
  vi.stubGlobal('sessionStorage', storage)
  return { send: vi.fn(), keepAliveSend: vi.fn(), backing }
})

vi.mock('./cognito-client', () => ({
  getCognitoClient: () => ({ send }),
  getCognitoKeepAliveClient: () => ({ send: keepAliveSend }),
}))
vi.mock('../config', () => ({ getCognitoClientId: () => 'test-client-id' }))

/** Unsigned JWT carrying only `exp`; the app decodes claims without verifying. */
function jwtExpiringAt(expSeconds: number): string {
  const payload = btoa(JSON.stringify({ exp: expSeconds })).replace(/=+$/, '')
  return `header.${payload}.signature`
}

const nowSeconds = Math.floor(Date.now() / 1000)
const VALID_TOKEN = jwtExpiringAt(nowSeconds + 3600)
const EXPIRED_TOKEN = jwtExpiringAt(nowSeconds - 3600)
const REFRESH_TOKEN = 'refresh-token'

function storeSession(accessToken: string, refreshToken: string | null): void {
  backing.set(AUTH_STORAGE_KEYS.ACCESS_TOKEN, accessToken)
  backing.set(AUTH_STORAGE_KEYS.ID_TOKEN, accessToken)
  if (refreshToken) {
    backing.set(AUTH_STORAGE_KEYS.REFRESH_TOKEN, refreshToken)
  }
}

function storedTokens(): Record<string, string | null> {
  return {
    access: backing.get(AUTH_STORAGE_KEYS.ACCESS_TOKEN) ?? null,
    id: backing.get(AUTH_STORAGE_KEYS.ID_TOKEN) ?? null,
    refresh: backing.get(AUTH_STORAGE_KEYS.REFRESH_TOKEN) ?? null,
  }
}

beforeEach(() => {
  backing.clear()
  send.mockReset()
  keepAliveSend.mockReset()
  useAuthStore.getState().clearCredentials()
  useAuthStore.getState().setSigningOut(false)
  vi.spyOn(console, 'warn').mockImplementation(() => undefined)
  vi.spyOn(console, 'error').mockImplementation(() => undefined)
})

afterEach(() => {
  vi.restoreAllMocks()
})

describe('checkAuthStatus', () => {
  it('is false with no session and never calls Cognito', async () => {
    await expect(checkAuthStatus()).resolves.toBe(false)
    expect(send).not.toHaveBeenCalled()
  })

  it('trusts an unexpired access token without a network call', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)

    await expect(checkAuthStatus()).resolves.toBe(true)
    expect(send).not.toHaveBeenCalled()
  })

  it('renews an expired access token and keeps the refresh token', async () => {
    storeSession(EXPIRED_TOKEN, REFRESH_TOKEN)
    send.mockResolvedValue({
      AuthenticationResult: { AccessToken: VALID_TOKEN, IdToken: VALID_TOKEN },
    })

    await expect(checkAuthStatus()).resolves.toBe(true)
    expect(storedTokens()).toEqual({
      access: VALID_TOKEN,
      id: VALID_TOKEN,
      refresh: REFRESH_TOKEN,
    })
  })

  it('discards the whole session when Cognito rejects the refresh token', async () => {
    storeSession(EXPIRED_TOKEN, REFRESH_TOKEN)
    useAuthStore.getState().setCredentials({
      accessKeyId: 'key',
      secretAccessKey: 'secret',
      sessionToken: 'session',
      expiration: nowSeconds + 3600,
    })
    send.mockRejectedValue(
      Object.assign(new Error('Refresh Token has expired'), {
        name: 'NotAuthorizedException',
      }),
    )

    await expect(checkAuthStatus()).resolves.toBe(false)
    expect(storedTokens()).toEqual({ access: null, id: null, refresh: null })
    expect(useAuthStore.getState().credentials).toBeNull()
  })

  it('discards the session when there is no refresh token to renew with', async () => {
    storeSession(EXPIRED_TOKEN, null)

    await expect(checkAuthStatus()).resolves.toBe(false)
    expect(send).not.toHaveBeenCalled()
    expect(storedTokens()).toEqual({ access: null, id: null, refresh: null })
  })

  it('keeps the session across a transient refresh failure', async () => {
    storeSession(EXPIRED_TOKEN, REFRESH_TOKEN)
    send.mockRejectedValue(new TypeError('Failed to fetch'))

    await expect(checkAuthStatus()).resolves.toBe(false)
    expect(storedTokens()).toEqual({
      access: EXPIRED_TOKEN,
      id: EXPIRED_TOKEN,
      refresh: REFRESH_TOKEN,
    })
  })
})

describe('logout', () => {
  const NO_TOKENS = { access: null, id: null, refresh: null }
  let location: { href: string }

  beforeEach(() => {
    location = { href: '/home' }
    vi.stubGlobal('window', { location })
  })

  afterEach(() => {
    Reflect.deleteProperty(globalThis, 'window')
  })

  it('revokes the stored refresh token over the keepalive client, then clears the session and navigates', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)
    keepAliveSend.mockResolvedValue({})

    await logout()

    expect(keepAliveSend).toHaveBeenCalledTimes(1)
    const command: unknown = keepAliveSend.mock.calls[0][0]
    expect(command).toBeInstanceOf(RevokeTokenCommand)
    expect((command as RevokeTokenCommand).input).toEqual({
      Token: REFRESH_TOKEN,
      ClientId: 'test-client-id',
    })
    expect(send).not.toHaveBeenCalled()
    expect(storedTokens()).toEqual(NO_TOKENS)
    expect(location.href).toBe('/login')
  })

  it('removes the tokens before the revocation settles and navigates only after it', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)
    let settleRevocation: () => void = () => undefined
    keepAliveSend.mockReturnValue(new Promise<void>((resolve) => { settleRevocation = resolve }))

    const loggedOut = logout()

    expect(storedTokens()).toEqual(NO_TOKENS)
    expect(location.href).toBe('/home')
    expect(useAuthStore.getState().signingOut).toBe(true)
    expect([...backing.values()].join()).not.toContain('signingOut')

    settleRevocation()
    await loggedOut
    expect(location.href).toBe('/login')
    expect(useAuthStore.getState().signingOut).toBe(true)
  })

  it('still signs out locally when Cognito rejects the revocation', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)
    keepAliveSend.mockRejectedValue(new TypeError('Failed to fetch'))

    await logout()

    expect(storedTokens()).toEqual(NO_TOKENS)
    expect(location.href).toBe('/login')
  })

  it('aborts a revocation that hangs and signs out after the timeout', async () => {
    vi.useFakeTimers()
    try {
      storeSession(VALID_TOKEN, REFRESH_TOKEN)
      keepAliveSend.mockImplementation((_command: unknown, options: { abortSignal: AbortSignal }) =>
        new Promise((_resolve, reject) => {
          options.abortSignal.addEventListener('abort', () => reject(new Error('aborted')))
        }),
      )

      const loggedOut = logout()
      await vi.advanceTimersByTimeAsync(LOGOUT_REVOKE_TIMEOUT_MS - 1)
      expect(location.href).toBe('/home')

      await vi.advanceTimersByTimeAsync(1)
      await loggedOut
      expect(location.href).toBe('/login')
    } finally {
      vi.useRealTimers()
    }
  })

  it('makes no Cognito call when no refresh token was persisted', async () => {
    storeSession(VALID_TOKEN, null)

    await logout()

    expect(keepAliveSend).not.toHaveBeenCalled()
    expect(storedTokens()).toEqual(NO_TOKENS)
    expect(location.href).toBe('/login')
  })

  it('joins a logout already in progress instead of revoking twice', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)
    keepAliveSend.mockResolvedValue({})

    await Promise.all([logout(), logout()])

    expect(keepAliveSend).toHaveBeenCalledTimes(1)
  })

  it('drops the AWS credentials and lands on the requested page', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)
    useAuthStore.getState().setCredentials({
      accessKeyId: 'test-access-key',
      secretAccessKey: 'secret',
      sessionToken: 'session',
      expiration: nowSeconds + 3600,
    })
    keepAliveSend.mockResolvedValue({})

    await logout('/login?passwordChanged=1')

    expect(useAuthStore.getState().credentials).toBeNull()
    expect(location.href).toBe('/login?passwordChanged=1')
  })

  it('lands on the latest explicit destination when a second logout joins', async () => {
    storeSession(VALID_TOKEN, REFRESH_TOKEN)
    keepAliveSend.mockResolvedValue({})

    await Promise.all([logout(), logout('/login?redirect=%2Fhome%2Fota%2Fjobs'), logout()])

    expect(location.href).toBe('/login?redirect=%2Fhome%2Fota%2Fjobs')
  })

  it('does not carry a destination over to the next logout', async () => {
    keepAliveSend.mockResolvedValue({})
    await logout('/login?passwordChanged=1')

    await logout()

    expect(location.href).toBe('/login')
  })

  it('keeps a refresh that answers mid-logout from restoring the session', async () => {
    storeSession(EXPIRED_TOKEN, REFRESH_TOKEN)
    let answerRefresh: (value: unknown) => void = () => undefined
    send.mockReturnValue(new Promise((resolve) => { answerRefresh = resolve }))
    keepAliveSend.mockResolvedValue({})

    const refreshed = refreshTokens()
    const loggedOut = logout()
    answerRefresh({ AuthenticationResult: { AccessToken: VALID_TOKEN, IdToken: VALID_TOKEN } })

    await expect(refreshed).resolves.toEqual({ ok: false, terminal: true })
    await loggedOut
    expect(storedTokens()).toEqual(NO_TOKENS)
  })
})

describe('refreshTokens', () => {
  it('leaves a session that another tab signed in to untouched', async () => {
    storeSession(EXPIRED_TOKEN, REFRESH_TOKEN)
    send.mockImplementation(() => {
      storeSession(VALID_TOKEN, 'other-tab-refresh-token')
      return Promise.resolve({ AuthenticationResult: { AccessToken: EXPIRED_TOKEN, IdToken: EXPIRED_TOKEN } })
    })

    await expect(refreshTokens()).resolves.toEqual({ ok: true })
    expect(storedTokens()).toEqual({
      access: VALID_TOKEN,
      id: VALID_TOKEN,
      refresh: 'other-tab-refresh-token',
    })
  })
})
