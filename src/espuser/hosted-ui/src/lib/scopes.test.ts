/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { controlsDevices, describeScopes, staysSignedIn } from './scopes.ts'

const IDENTITY = { label: 'Identity', detail: 'Your Espressif User ID', icon: 'identity' }

describe('describeScopes', () => {
  it('names each grant and says what it gives the app, once each', () => {
    assert.deepEqual(describeScopes(['openid', 'email', 'profile', 'email']), [
      IDENTITY,
      { label: 'Email', detail: 'Your email address', icon: 'email' },
      { label: 'Profile', detail: 'Name, language and photo', icon: 'profile' },
    ])
  })

  it('leaves smart home control out of the list, which the heading line already says (negative)', () => {
    assert.deepEqual(describeScopes(['openid', 'email', 'phone', 'profile', 'offline_access', 'smarthome']).map(g => g.label),
      ['Identity', 'Email', 'Phone', 'Profile'])
  })

  it('always says the app learns who you are, even when it asked for nothing else', () => {
    assert.deepEqual(describeScopes([]), [IDENTITY])
  })

  it('leaves offline access out of the list, which the screen states apart as how long access lasts', () => {
    assert.deepEqual(describeScopes(['openid', 'offline_access']), [IDENTITY])
  })

  it('names a scope it has no words for rather than hiding it (negative)', () => {
    assert.deepEqual(describeScopes(['devices:write']), [IDENTITY, { label: 'devices:write', icon: 'other' }])
  })
})

describe('controlsDevices', () => {
  it('is true only when the app asked for smart home control (negative: an app without it is not said to control devices)', () => {
    assert.equal(controlsDevices(['openid', 'smarthome', 'offline_access']), true)
    assert.equal(controlsDevices(['openid', 'email', 'offline_access']), false)
  })
})

describe('staysSignedIn', () => {
  it('is true only when the app asked for offline access', () => {
    assert.equal(staysSignedIn(['openid', 'offline_access']), true)
    assert.equal(staysSignedIn(['openid', 'smarthome']), false)
  })
})
