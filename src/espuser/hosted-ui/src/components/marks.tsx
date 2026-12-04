/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { JSX } from 'preact'
import type { ClientIdentity } from '../lib/known-clients.ts'
import type { GrantIcon } from '../lib/scopes.ts'
import { inlineLogo } from '../lib/select-screen.ts'

// Brand marks ship with the app, never from the operator-written registry.

/** Google's G, its paths copied unchanged from the sample button in Google's sign-in branding guidelines, which forbid redrawing or recolouring it. */
export const GoogleMark = () => (
  <svg viewBox="10 10 20 20" width="20" height="20" aria-hidden="true">
    <path d="M29.6 20.2273C29.6 19.5182 29.5364 18.8364 29.4182 18.1818H20V22.05H25.3818C25.15 23.3 24.4455 24.3591 23.3864 25.0682V27.5773H26.6182C28.5091 25.8364 29.6 23.2727 29.6 20.2273Z" fill="#4285F4"/>
    <path d="M20 30C22.7 30 24.9636 29.1045 26.6181 27.5773L23.3863 25.0682C22.4909 25.6682 21.3454 26.0227 20 26.0227C17.3954 26.0227 15.1909 24.2636 14.4045 21.9H11.0636V24.4909C12.7091 27.7591 16.0909 30 20 30Z" fill="#34A853"/>
    <path d="M14.4045 21.9C14.2045 21.3 14.0909 20.6591 14.0909 20C14.0909 19.3409 14.2045 18.7 14.4045 18.1V15.5091H11.0636C10.3864 16.8591 10 18.3864 10 20C10 21.6136 10.3864 23.1409 11.0636 24.4909L14.4045 21.9Z" fill="#FBBC04"/>
    <path d="M20 13.9773C21.4681 13.9773 22.7863 14.4818 23.8227 15.4727L26.6909 12.6045C24.9591 10.9909 22.6954 10 20 10C16.0909 10 12.7091 12.2409 11.0636 15.5091L14.4045 18.1C15.1909 15.7364 17.3954 13.9773 20 13.9773Z" fill="#E94235"/>
  </svg>
)

/** GitHub's Invertocat from GitHub's logo download, unmodified; currentColor keeps it the black or white GitHub allows. */
export const GitHubMark = () => (
  <svg viewBox="0 0 98 96" width="20" height="20" fill="currentColor" aria-hidden="true">
    <path d="M41.4395 69.3848C28.8066 67.8535 19.9062 58.7617 19.9062 46.9902C19.9062 42.2051 21.6289 37.0371 24.5 33.5918C23.2559 30.4336 23.4473 23.7344 24.8828 20.959C28.7109 20.4805 33.8789 22.4902 36.9414 25.2656C40.5781 24.1172 44.4062 23.543 49.0957 23.543C53.7852 23.543 57.6133 24.1172 61.0586 25.1699C64.0254 22.4902 69.2891 20.4805 73.1172 20.959C74.457 23.543 74.6484 30.2422 73.4043 33.4961C76.4668 37.1328 78.0937 42.0137 78.0937 46.9902C78.0937 58.7617 69.1934 67.6621 56.3691 69.2891C59.623 71.3945 61.8242 75.9883 61.8242 81.252L61.8242 91.2051C61.8242 94.0762 64.2168 95.7031 67.0879 94.5547C84.4102 87.9512 98 70.6289 98 49.1914C98 22.1074 75.9883 6.69539e-07 48.9043 4.309e-07C21.8203 1.92261e-07 -1.9479e-07 22.1074 -4.3343e-07 49.1914C-6.20631e-07 70.4375 13.4941 88.0469 31.6777 94.6504C34.2617 95.6074 36.75 93.8848 36.75 91.3008L36.75 83.6445C35.4102 84.2188 33.6875 84.6016 32.1562 84.6016C25.8398 84.6016 22.1074 81.1563 19.4277 74.7441C18.375 72.1602 17.2266 70.6289 15.0254 70.3418C13.877 70.2461 13.4941 69.7676 13.4941 69.1934C13.4941 68.0449 15.4082 67.1836 17.3223 67.1836C20.0977 67.1836 22.4902 68.9063 24.9785 72.4473C26.8926 75.2227 28.9023 76.4668 31.2949 76.4668C33.6875 76.4668 35.2187 75.6055 37.4199 73.4043C39.0469 71.7773 40.291 70.3418 41.4395 69.3848Z"/>
  </svg>
)

/** Drawn for any provider without a mark of its own. */
export const GenericMark = () => (
  <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" strokeWidth="1.6"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M12 2L4 6v6c0 5 3.4 8.4 8 10 4.6-1.6 8-5 8-10V6z"/><path d="M9 12l2 2 4-4"/>
  </svg>
)

export const ChevronMark = () => (
  <svg class="chevron" viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" strokeWidth="1.8"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="m9 6 6 6-6 6"/>
  </svg>
)

export const MailMark = () => (
  <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" strokeWidth="1.6"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <rect x="3" y="5" width="18" height="14" rx="2"/><path d="m3 7 9 6 9-6"/>
  </svg>
)

/** Apple's "Left-aligned - Black - Medium" logo file, unmodified: Apple allows only its own artwork, at the button's full height with its built-in padding. */
export const AppleMark = () => (
  <svg class="apple-logo" viewBox="0 0 31 44" aria-hidden="true">
    <rect fill="#FFFFFF" x="0" y="0" width="31" height="44"/>
    <path d="M15.7099491,14.8846154 C16.5675461,14.8846154 17.642562,14.3048315 18.28274,13.5317864 C18.8625238,12.8312142 19.2852829,11.852829 19.2852829,10.8744437 C19.2852829,10.7415766 19.2732041,10.6087095 19.2490464,10.5 C18.2948188,10.5362365 17.1473299,11.140178 16.4588366,11.9494596 C15.9152893,12.56548 15.4200572,13.5317864 15.4200572,14.5222505 C15.4200572,14.6671964 15.4442149,14.8121424 15.4562937,14.8604577 C15.5166879,14.8725366 15.6133185,14.8846154 15.7099491,14.8846154 Z M12.6902416,29.5 C13.8618881,29.5 14.3812778,28.714876 15.8428163,28.714876 C17.3285124,28.714876 17.6546408,29.4758423 18.9591545,29.4758423 C20.2395105,29.4758423 21.0971074,28.292117 21.9063891,27.1325493 C22.8123013,25.8038779 23.1867451,24.4993643 23.2109027,24.4389701 C23.1263509,24.4148125 20.6743484,23.4122695 20.6743484,20.5979021 C20.6743484,18.1579784 22.6069612,17.0588048 22.7156707,16.974253 C21.4353147,15.1382708 19.490623,15.0899555 18.9591545,15.0899555 C17.5217737,15.0899555 16.3501271,15.9596313 15.6133185,15.9596313 C14.8161157,15.9596313 13.7652575,15.1382708 12.521138,15.1382708 C10.1536872,15.1382708 7.75,17.0950413 7.75,20.7911634 C7.75,23.0861411 8.64383344,25.513986 9.74300699,27.0842339 C10.6851558,28.4129053 11.5065162,29.5 12.6902416,29.5 Z" fill="#000000" fillRule="nonzero"/>
  </svg>
)

/** Drawn, like WarnMark, so an assist line's mark renders the same on every platform. */
export const AlertMark = () => (
  <svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" strokeWidth="2"
       strokeLinecap="round" aria-hidden="true">
    <circle cx="12" cy="12" r="9"/><path d="M12 7.5v5.5M12 16.5v.01"/>
  </svg>
)

export const WarnMark = () => (
  <svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" strokeWidth="2"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M12 3.5 2.5 20h19z"/><path d="M12 10v4.5M12 17.5v.01"/>
  </svg>
)

/** A password check's state: met, not yet met, and the one way the match can fail. */
export const TickMark = () => (
  <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="m5 12.5 4.5 4.5L19 7.5"/></svg>
)
export const RingMark = () => (
  <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true"><circle cx="12" cy="12" r="7"/></svg>
)
export const CrossMark = () => (
  <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" strokeWidth="2.6" strokeLinecap="round" aria-hidden="true"><path d="M7 7l10 10M17 7 7 17"/></svg>
)

/** Show/hide password, drawn rather than an emoji so it renders the same everywhere. */
export const EyeMark = ({ off }: { off?: boolean }) => (
  <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" strokeWidth="1.6"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    <path d="M2 12s3.6-6.5 10-6.5S22 12 22 12s-3.6 6.5-10 6.5S2 12 2 12Z"/>
    <circle cx="12" cy="12" r="2.6"/>
    {off ? <path d="m4 4 16 16"/> : null}
  </svg>
)

/** The Espressif symbol: the wordmark's lead and, alone, the account's side of the consent screen. */
const SYMBOL = (
  <>
    <path d="M6.93,15.65a1.48,1.48,0,1,1-1.48-1.48,1.48,1.48,0,0,1,1.48,1.48" fill="#e7352c"/>
    <path d="M19.84,14.11a15.34,15.34,0,0,0-13-13A9.73,9.73,0,0,0,4.69,2.66V4.09A12.18,12.18,0,0,1,16.86,16.25h1.43a10.25,10.25,0,0,0,1.55-2.14" fill="#e7352c"/>
    <path d="M21,9.62A9.62,9.62,0,0,0,11.33,0c-.34,0-.67,0-1,.05l-.22.64A16.55,16.55,0,0,1,20.25,10.82l.64-.23c0-.32.06-.64.06-1" fill="#e7352c"/>
    <path d="M11.44,21A11.44,11.44,0,0,1,0,9.61,11.36,11.36,0,0,1,3.35,1.52L4,2.13a10.56,10.56,0,0,0,0,15,10.56,10.56,0,0,0,15,0l.61.61A11.35,11.35,0,0,1,11.44,21" fill="#e7352c"/>
    <path d="M11.31,16.91A6.65,6.65,0,0,0,8.7,11,6.51,6.51,0,0,0,5.35,9.64.61.61,0,0,1,4.82,9a.59.59,0,0,1,.65-.54,7.85,7.85,0,0,1,7,8.58,6.85,6.85,0,0,1-.26,1.35l1.74.49a9.66,9.66,0,0,0,1.5-.57,10.64,10.64,0,0,0,.19-2.05A11,11,0,0,0,6.31,5.4a4.84,4.84,0,0,0-1.75,0A3.81,3.81,0,0,0,2.67,6.57a3.74,3.74,0,0,0,1.67,6,8.66,8.66,0,0,0,.94.17h0a3.51,3.51,0,0,1,2.92,3.46,3.47,3.47,0,0,1-.56,1.89l1.2.77a8.91,8.91,0,0,0,1.8.3,6.58,6.58,0,0,0,.66-2.3" fill="#e7352c"/>
  </>
)

export const EspressifMark = () => (
  <svg viewBox="0 0 21.04 21.04" width="28" height="28" role="img" aria-label="Espressif">{SYMBOL}</svg>
)

const GRANT_PATHS: Record<GrantIcon, JSX.Element> = {
  identity: <><rect x="3" y="5" width="18" height="14" rx="2.5"/><circle cx="9" cy="11" r="2.2"/><path d="M5.8 16.2c.6-1.5 1.8-2.3 3.2-2.3s2.6.8 3.2 2.3M14.5 10h4M14.5 13.5h3"/></>,
  profile: <><circle cx="12" cy="8.5" r="3.5"/><path d="M5 20c.9-3.6 3.7-5.5 7-5.5s6.1 1.9 7 5.5"/></>,
  email: <><rect x="3" y="5" width="18" height="14" rx="2"/><path d="m3 7 9 6 9-6"/></>,
  phone: <path d="M6.5 3.5h3l1.5 4-2 1.5a11 11 0 0 0 6 6l1.5-2 4 1.5v3a2 2 0 0 1-2 2A16 16 0 0 1 4.5 5.5a2 2 0 0 1 2-2z"/>,
  sessions: <><rect x="3" y="4.5" width="13" height="9.5" rx="1.5"/><path d="M6.5 18h6"/><rect x="17" y="8.5" width="4.5" height="10" rx="1.2"/></>,
  other: <><circle cx="12" cy="12" r="8.5"/><path d="M12 8v4.5M12 15.5v.01"/></>,
}

/** A consent grant's icon, drawn so every row reads the same on every platform. */
export const GrantMark = ({ icon }: { icon: GrantIcon }) => (
  <svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" strokeWidth="1.7"
       strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">{GRANT_PATHS[icon]}</svg>
)

/** Stands in for an app that registered no logo, so the screen never shows a blank tile. */
export const AppMark = () => (
  <svg viewBox="0 0 24 24" width="28" height="28" fill="none" stroke="currentColor" strokeWidth="1.6"
       strokeLinejoin="round" aria-hidden="true">
    <rect x="3.5" y="3.5" width="7" height="7" rx="2"/><rect x="13.5" y="3.5" width="7" height="7" rx="2"/>
    <rect x="3.5" y="13.5" width="7" height="7" rx="2"/><rect x="13.5" y="13.5" width="7" height="7" rx="3.5"/>
  </svg>
)

/** OpenAI's Blossom, for ChatGPT and Codex: the PNGs from OpenAI's logo kit (openai.com/brand), unchanged, black on the light theme and white on the dark one; their own margin is the clear space the guidelines ask for. */
export const OpenAIMark = () => <span class="brand-openai" aria-hidden="true" />

/** Claude's spark, for Claude and Claude Code: the Clay PNG from Anthropic's press kit, unchanged, which reads on both themes. */
export const ClaudeMark = () => <span class="brand-claude" aria-hidden="true" />

/** Zed's logomark, the path copied unchanged from the SVG on zed.dev/brand; .brand-mono fills it pure black or white, two of the three colours Zed allows. */
export const ZedMark = () => (
  <svg class="brand-mono brand-inset" viewBox="0 0 90 90" aria-hidden="true">
    <path fillRule="evenodd" clipRule="evenodd" d="M8.4375 5.625C6.8842 5.625 5.625 6.8842 5.625 8.4375V70.3125H0V8.4375C0 3.7776 3.7776 0 8.4375 0H83.7925C87.551 0 89.4333 4.5442 86.7756 7.20186L40.3642 53.6133H53.4375V47.8125H59.0625V55.0195C59.0625 57.3495 57.1737 59.2383 54.8438 59.2383H34.7392L25.0712 68.9062H68.9062V33.75H74.5312V68.9062C74.5312 72.0128 72.0128 74.5312 68.9062 74.5312H19.4462L9.60248 84.375H81.5625C83.1158 84.375 84.375 83.1158 84.375 81.5625V19.6875H90V81.5625C90 86.2224 86.2224 90 81.5625 90H6.20749C2.44898 90 0.566723 85.4558 3.22438 82.7981L49.46 36.5625H36.5625V42.1875H30.9375V35.1562C30.9375 32.8263 32.8263 30.9375 35.1562 30.9375H55.085L64.9288 21.0938H21.0938V56.25H15.4688V21.0938C15.4688 17.9871 17.9871 15.4688 21.0938 15.4688H70.5538L80.3975 5.625H8.4375Z"/>
  </svg>
)

/** Drawn for an AI agent or other app that signs in by its metadata document and has no mark of its own: a spark, the common sign of an AI assistant. */
export const AgentMark = () => (
  <svg viewBox="0 0 24 24" width="26" height="26" fill="none" stroke="currentColor" strokeWidth="1.6"
       strokeLinejoin="round" strokeLinecap="round" aria-hidden="true">
    <path d="M10 3.5c.6 3.9 2.6 5.9 6.5 6.5-3.9.6-5.9 2.6-6.5 6.5-.6-3.9-2.6-5.9-6.5-6.5 3.9-.6 5.9-2.6 6.5-6.5z"/>
    <path d="M18 14.5c.3 1.8 1.2 2.7 3 3-1.8.3-2.7 1.2-3 3-.3-1.8-1.2-2.7-3-3 1.8-.3 2.7-1.2 3-3z"/>
  </svg>
)

/** A client's mark: its maker's, the agent spark for any other metadata-document client, else its registered logo or the generic app icon. */
export const ClientMark = ({ client }: { client: ClientIdentity }) => {
  if (client.brand === 'claude') return <ClaudeMark />
  if (client.brand === 'openai') return <OpenAIMark />
  if (client.brand === 'zed') return <ZedMark />
  if (client.agent) return <AgentMark />
  return <AppLogo logoURI={client.logoURI} />
}

/** Who owns the mark on a client's tile, for its tooltip: OpenAI's guidelines ask that its logo be acknowledged as OpenAI's. */
export function markOwner(client: ClientIdentity): string | undefined {
  if (client.brand === 'claude') return 'The Claude logo is a trademark of Anthropic, PBC.'
  if (client.brand === 'openai') return 'The OpenAI logo is a trademark of OpenAI.'
  if (client.brand === 'zed') return 'The Zed logo is a trademark of Zed Industries, Inc.'
  return undefined
}

/** An app's registered logo, fitted whole inside its tile on a white ground so a dark logo stays visible in dark mode; the generic icon when it has none. */
export const AppLogo = ({ logoURI }: { logoURI?: string }) => {
  const src = inlineLogo(logoURI)
  return src ? <img class="app-logo" src={src} alt="" /> : <AppMark />
}

/** The Espressif wordmark, inline so it needs no request and its lettering follows currentColor. */
export const Wordmark = () => (
  <svg viewBox="0 0 116.84 21.04" role="img" aria-label="Espressif">
    {SYMBOL}
    <rect x="104.18" y="3.17" width="2.21" height="14.7" fill="currentColor"/>
    <path d="M68.39,11.73a2.51,2.51,0,0,0,1.46-2.41V5.81a2.64,2.64,0,0,0-.78-1.95,2.6,2.6,0,0,0-1.78-.7H60.91V17.89h2.22V12H65.4a2,2,0,0,1,2,1.74l.87,4.17h2.42L69.75,14a3,3,0,0,0-1.36-2.22M63.13,5.24v0h3.8a.75.75,0,0,1,.71.84v3a.75.75,0,0,1-.71.84h-3.8Z" fill="currentColor"/>
    <path d="M29.09,3.87a2.67,2.67,0,0,0-.78,2v9.4a2.64,2.64,0,0,0,.78,1.95,2.62,2.62,0,0,0,1.78.7h6V15.82h-5.6a.76.76,0,0,1-.72-.84V11.2H36V9.14H30.52V6.08a.76.76,0,0,1,.72-.84h5.6V3.17h-6a2.66,2.66,0,0,0-1.78.7" fill="currentColor"/>
    <path d="M111.24,5.24h5.6V3.17h-6a2.66,2.66,0,0,0-1.78.7,2.71,2.71,0,0,0-.78,2v12h2.21V11.2H116V9.14h-5.52V6.08a.76.76,0,0,1,.72-.84" fill="currentColor"/>
    <path d="M45.2,9.14H41.77A.79.79,0,0,1,41,8.35V6.08a.75.75,0,0,1,.71-.84H47.2V3.17H41.33a2.66,2.66,0,0,0-1.78.7,2.67,2.67,0,0,0-.78,2V8.88a2.59,2.59,0,0,0,2.58,2.59h3.44a.79.79,0,0,1,.79.79V15a.76.76,0,0,1-.72.84H38.77v2.07h6.46a2.55,2.55,0,0,0,2.56-2.66v-3.5A2.58,2.58,0,0,0,45.2,9.14" fill="currentColor"/>
    <path d="M72.65,3.87a2.67,2.67,0,0,0-.78,2v9.4a2.64,2.64,0,0,0,.78,1.95,2.62,2.62,0,0,0,1.78.7h6V15.82h-5.6a.75.75,0,0,1-.71-.84V11.2h5.51V9.14H74.08V6.08a.75.75,0,0,1,.71-.84h5.6V3.17h-6a2.66,2.66,0,0,0-1.78.7" fill="currentColor"/>
    <path d="M88.76,9.14H85.33a.79.79,0,0,1-.79-.79V6.08a.75.75,0,0,1,.71-.84h5.51V3.17H84.88a2.64,2.64,0,0,0-1.77.7,2.67,2.67,0,0,0-.78,2V8.88a2.58,2.58,0,0,0,2.58,2.59h3.43a.79.79,0,0,1,.79.79V15a.75.75,0,0,1-.71.84H82.33v2.07h6.46a2.6,2.6,0,0,0,1.77-.71,2.63,2.63,0,0,0,.79-2v-3.5a2.58,2.58,0,0,0-2.59-2.58" fill="currentColor"/>
    <path d="M99.6,9.14H96.17a.79.79,0,0,1-.79-.79V6.08a.75.75,0,0,1,.71-.84h5.51V3.17H95.73a2.66,2.66,0,0,0-1.78.7,2.67,2.67,0,0,0-.78,2V8.88a2.59,2.59,0,0,0,2.58,2.59h3.44a.79.79,0,0,1,.79.79V15a.76.76,0,0,1-.72.84H93.17v2.07h6.46a2.55,2.55,0,0,0,2.56-2.66v-3.5A2.58,2.58,0,0,0,99.6,9.14" fill="currentColor"/>
    <path d="M56.48,3.16H49.79V17.89H52V12.17h4.48a2.57,2.57,0,0,0,1.77-.7,2.63,2.63,0,0,0,.79-2V5.81a2.65,2.65,0,0,0-.79-1.95,2.57,2.57,0,0,0-1.77-.7m.34,6.11a.75.75,0,0,1-.71.84H52V5.22h4.11a.75.75,0,0,1,.71.84Z" fill="currentColor"/>
  </svg>
)
