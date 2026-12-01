/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

export type GrantIcon = 'identity' | 'profile' | 'email' | 'phone' | 'sessions' | 'other'

export interface Grant {
  label: string
  detail?: string
  icon: GrantIcon
}

const SMART_HOME = 'smarthome'
const IDENTITY: Grant = { label: 'Identity', detail: 'Your Espressif User ID', icon: 'identity' }

const GRANTS: Record<string, Grant> = {
  openid: IDENTITY,
  email: { label: 'Email', detail: 'Your email address', icon: 'email' },
  phone: { label: 'Phone', detail: 'Your phone number', icon: 'phone' },
  profile: { label: 'Profile', detail: 'Name, language and photo', icon: 'profile' },
  'account:sessions': { label: 'Devices', detail: 'See and sign out the devices you are signed in on', icon: 'sessions' },
}

/** The scope that asks for a grant no sign-out ends (OIDC Core 1.0 §11). */
const OFFLINE_ACCESS = 'offline_access'

/** Whether the app asks to control the person's devices, which the screen then says outright, as an assistant link must: ['openid', 'smarthome'] -> true. */
export function controlsDevices(scopes: string[]): boolean {
  return scopes.includes(SMART_HOME)
}

/** Whether the screen adds its stay-signed-in line: offline access is how long access lasts, not more data, so it is said apart from the list. */
export function staysSignedIn(scopes: string[]): boolean {
  return scopes.includes(OFFLINE_ACCESS)
}

/** One line per grant on the consent screen; smart home control is said in the heading line instead, so it is not listed: ['openid', 'smarthome', 'email'] -> Identity, Email; an unknown scope is listed by its own name. */
export function describeScopes(scopes: string[]): Grant[] {
  const rest = scopes.filter(scope => scope !== OFFLINE_ACCESS && scope !== SMART_HOME).map(scope => GRANTS[scope] ?? { label: scope, icon: 'other' as const })
  const grants = [IDENTITY, ...rest]
  return grants.filter((grant, i) => grants.findIndex(g => g.label === grant.label) === i)
}
