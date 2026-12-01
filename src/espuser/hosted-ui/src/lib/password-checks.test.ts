/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { allMet, BASIC_PASSWORD_RULES, passwordChecks } from './password-checks.ts'

const POOL = { min_length: 8, require_uppercase: true, require_lowercase: true, require_digits: true, require_symbols: true }
const states = (password: string, confirm = '', done = false, rules: typeof POOL | undefined = POOL) =>
  passwordChecks(rules, password, confirm, done).map(c => [c.text, c.state])

describe('passwordChecks', () => {
  it('checks the basic rules, rmng\'s own pools\' policy, when the page has no others', () => {
    assert.deepEqual(passwordChecks(BASIC_PASSWORD_RULES, '', '', false).map(c => c.text),
      ['At least 8 characters', 'Upper and lowercase letters', 'A number', 'A symbol', 'Passwords match'])
  })

  it('lists the pool\'s own rules, then the match, each met as the password satisfies it', () => {
    assert.deepEqual(states('Password1'), [
      ['At least 8 characters', 'met'], ['Upper and lowercase letters', 'met'], ['A number', 'met'], ['A symbol', 'unmet'], ['Passwords match', 'unmet'],
    ])
    assert.ok(allMet(passwordChecks(POOL, 'Str0ng!pass', 'Str0ng!pass', true)))
  })

  it('names only the rules the pool has, with its own minimum length', () => {
    assert.deepEqual(states('abcdefghij', '', false, { min_length: 10, require_lowercase: true } as typeof POOL).map(([text]) => text),
      ['At least 10 characters', 'A lowercase letter', 'Passwords match'])
  })

  it('shows no rules at all when the provider sent none, only the match (negative)', () => {
    assert.deepEqual(passwordChecks(undefined, 'anything', 'anything', true).map(c => [c.text, c.state]), [['Passwords match', 'met']])
  })

  it('says the passwords differ only once the repeat is done, never mid-word (negative)', () => {
    assert.equal(states('Str0ng!pass', 'Str0ng', false).at(-1)?.[1], 'unmet')
    assert.equal(states('Str0ng!pass', 'Str0ng!pas5', true).at(-1)?.[1], 'failed')
    assert.ok(!allMet(passwordChecks(POOL, 'Str0ng!pass', 'Str0ng!pas5', true)))
  })

  it('counts as a symbol only what Cognito does, so the page never ticks one the pool will refuse (negative)', () => {
    const symbol = (p: string) => passwordChecks({ require_symbols: true }, p, '', false)[0]?.state
    assert.equal(symbol('pass!word'), 'met')
    assert.equal(symbol('pass word'), 'met', 'a space inside the password counts')
    assert.equal(symbol(' password'), 'unmet', 'a leading space does not')
    assert.equal(symbol('pass£word'), 'unmet', '£ is not one of Cognito\'s special characters')
  })
})
