/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

export interface PasswordRules {
  min_length?: number
  require_uppercase?: boolean
  require_lowercase?: boolean
  require_digits?: boolean
  require_symbols?: boolean
}

/** The basic rules the page checks a new password against: rmng's own pools' policy (cdk/utils/app_common.py), also Cognito's default; only the pool accepts or refuses, so a pool with other rules may still answer differently. */
export const BASIC_PASSWORD_RULES: PasswordRules = { min_length: 8, require_uppercase: true, require_lowercase: true, require_digits: true, require_symbols: true }

export type CheckState = 'met' | 'unmet' | 'failed'

export interface PasswordCheck {
  key: string
  text: string
  state: CheckState
}

// Cognito's own special characters (its password policy documentation), so a tick here is one the pool also counts.
const SYMBOL = /[\^$*.[\]{}()?"!@#%&/\\,><':;|_~`=+-]/
// Cognito also counts a space, but not at either end.
const INNER_SPACE = /\S\s+\S/

const met = (ok: boolean): CheckState => ok ? 'met' : 'unmet'

/** The checklist under the new-password fields: the pool's own rules, then whether the repeat matches; no rules when the provider sent none: ({min_length: 8}, 'abc', '', false) -> At least 8 characters (unmet), Passwords match (unmet). */
export function passwordChecks(rules: PasswordRules | undefined, password: string, confirm: string, confirmDone: boolean): PasswordCheck[] {
  const checks: PasswordCheck[] = []
  if (rules?.min_length) checks.push({ key: 'length', text: `At least ${rules.min_length} characters`, state: met(password.length >= rules.min_length) })
  const upper = /[A-Z]/.test(password)
  const lower = /[a-z]/.test(password)
  if (rules?.require_uppercase && rules.require_lowercase) checks.push({ key: 'case', text: 'Upper and lowercase letters', state: met(upper && lower) })
  else if (rules?.require_uppercase) checks.push({ key: 'upper', text: 'An uppercase letter', state: met(upper) })
  else if (rules?.require_lowercase) checks.push({ key: 'lower', text: 'A lowercase letter', state: met(lower) })
  if (rules?.require_digits) checks.push({ key: 'digit', text: 'A number', state: met(/[0-9]/.test(password)) })
  if (rules?.require_symbols) checks.push({ key: 'symbol', text: 'A symbol', state: met(SYMBOL.test(password) || INNER_SPACE.test(password)) })
  const same = confirm !== '' && confirm === password
  // Said only once the repeat could be complete, so it never scolds a person mid-word.
  const differs = confirm !== '' && !same && (confirmDone || confirm.length >= password.length)
  checks.push({ key: 'match', text: differs ? 'Passwords don’t match' : 'Passwords match', state: same ? 'met' : differs ? 'failed' : 'unmet' })
  return checks
}

export function allMet(checks: PasswordCheck[]): boolean {
  return checks.every(c => c.state === 'met')
}
