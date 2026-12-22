/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ClaimingConfigResponse } from "@/api/claiming";
import { statusCodeOf } from "./http-status.utils";

/** Modes the config API accepts; the server rejects a recognised but unimplemented one. */
export const CLAIMING_MODES = ["user_authenticated"] as const;

export type ClaimingMode = (typeof CLAIMING_MODES)[number];

/** A translation key with the English text shown until it is translated. */
export interface ClaimingMessage {
  labelKey: string;
  fallback: string;
}

export const CLAIMING_MODE_LABELS: Readonly<Record<ClaimingMode, ClaimingMessage>> = {
  user_authenticated: { labelKey: "modes.userAuthenticated", fallback: "User authenticated" },
};

export function isClaimingMode(mode: string): mode is ClaimingMode {
  return (CLAIMING_MODES as readonly string[]).includes(mode);
}

/** Server-side defaults, shown as hints; the server applies them to an omitted quota and to zero validity years, so the form leaves a blank quota out and sends 0 for a blank validity. */
export const SERVER_DEFAULTS = {
  maxNodesPerClaimant: 20,
  leafValidityYears: 100,
  caValidityYears: 120,
} as const;

/** The server's upper bound on any quota, default or override. */
export const MAX_NODES_LIMIT = 10000;

/** Claiming serves requests only once a mode is configured and a CA the current signing key minted exists; anything less leaves it failing closed. */
export function isClaimingActive({ config, ca_matches_key }: ClaimingConfigResponse): boolean {
  return config.mode.trim() !== "" && ca_matches_key;
}

/** A CA is published but the signing key did not mint it, as after a reinstall: only replacing it lets claiming work. */
export function hasCAKeyMismatch({ ca_minted, ca_matches_key }: ClaimingConfigResponse): boolean {
  return ca_minted && !ca_matches_key;
}

export const CA_KEY_MISMATCH_ERROR: ClaimingMessage = {
  labelKey: "enable.errors.caKeyMismatch",
  fallback: "The published claiming CA does not match the current signing key, as happens after the claiming stack is reinstalled. Replace the CA to enable claiming.",
};

export const NOT_PERMITTED_ERROR: ClaimingMessage = {
  labelKey: "errors.notPermitted",
  fallback: "You are not allowed to manage assisted claiming.",
};

export const GENERIC_ERROR: ClaimingMessage = {
  labelKey: "errors.generic",
  fallback: "Something went wrong. Try again.",
};

const ENABLE_ERROR_MESSAGES: Partial<Record<number, ClaimingMessage>> = {
  400: {
    labelKey: "enable.errors.invalidConfig",
    fallback: "The configuration was rejected. Check the fields and try again.",
  },
  403: NOT_PERMITTED_ERROR,
  409: CA_KEY_MISMATCH_ERROR,
};

/** Maps a failed enable to a translatable message; backend text is never shown. */
export function enableClaimingErrorMessage(error: unknown): ClaimingMessage {
  const status = statusCodeOf(error);
  return (status && ENABLE_ERROR_MESSAGES[status]) || GENERIC_ERROR;
}
