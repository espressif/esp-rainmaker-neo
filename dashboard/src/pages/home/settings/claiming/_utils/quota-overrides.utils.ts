/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type {
  CreateQuotaOverrideRequest,
  QuotaOverride,
} from "@/api/claiming";
import {
  GENERIC_ERROR,
  NOT_PERMITTED_ERROR,
  type ClaimingMessage,
} from "./claiming-config.utils";
import { statusCodeOf } from "./http-status.utils";

export const QUOTA_OVERRIDE_SEARCH_FIELDS = ["user_id", "user_name", "max_nodes"] as const;

export type QuotaOverrideSearchField = (typeof QUOTA_OVERRIDE_SEARCH_FIELDS)[number];

export interface QuotaOverrideSearch {
  field: QuotaOverrideSearchField;
  value: string;
}

export type QuotaOverrideAction = "create" | "update" | "delete";

/** How the admin names the user when adding an override; the API takes exactly one of the two. */
export const QUOTA_OVERRIDE_IDENTIFIER_TYPES = ["user_name", "user_id"] as const;

export type QuotaOverrideIdentifierType = (typeof QUOTA_OVERRIDE_IDENTIFIER_TYPES)[number];

const DIGITS_ONLY = /^\d+$/;

/** The table is fetched whole, so search runs here: substring match on the text columns, exact match on the quota. */
export function filterQuotaOverrides(
  quotaOverrides: QuotaOverride[],
  { field, value }: QuotaOverrideSearch,
): QuotaOverride[] {
  const term = value.trim();
  if (!term) {
    return quotaOverrides;
  }
  if (field === "max_nodes") {
    if (!DIGITS_ONLY.test(term)) {
      return [];
    }
    const maxNodes = Number(term);
    return quotaOverrides.filter((quotaOverride) => quotaOverride.max_nodes === maxNodes);
  }
  const needle = term.toLowerCase();
  return quotaOverrides.filter((quotaOverride) =>
    quotaOverride[field].toLowerCase().includes(needle),
  );
}

/** The API returns scan order, which shifts between fetches; a fixed order keeps a row on the same page after a refetch. Rows whose account is gone (no user name) sink to the end. */
export function sortQuotaOverrides(quotaOverrides: QuotaOverride[]): QuotaOverride[] {
  return [...quotaOverrides].sort((a, b) => {
    if (!a.user_name !== !b.user_name) {
      return a.user_name ? -1 : 1;
    }
    return a.user_name.localeCompare(b.user_name) || a.user_id.localeCompare(b.user_id);
  });
}

export function pageCountOf(rowCount: number, pageSize: number): number {
  return Math.max(1, Math.ceil(rowCount / pageSize));
}

/** Clamps a page index into range, e.g. after deleting the only row on the last page. */
export function clampPageIndex(pageIndex: number, rowCount: number, pageSize: number): number {
  return Math.min(pageIndex, pageCountOf(rowCount, pageSize) - 1);
}

export function slicePage<T>(rows: T[], pageIndex: number, pageSize: number): T[] {
  const start = pageIndex * pageSize;
  return rows.slice(start, start + pageSize);
}

export function toQuotaOverrideTarget(
  identifierType: QuotaOverrideIdentifierType,
  identifier: string,
): Pick<CreateQuotaOverrideRequest, "user_id" | "user_name"> {
  return { [identifierType]: identifier.trim() };
}

const INVALID_REQUEST_ERROR: ClaimingMessage = {
  labelKey: "errors.invalidRequest",
  fallback: "The request was rejected. Check the user and quota and try again.",
};

const OVERRIDE_NOT_FOUND_ERROR: ClaimingMessage = {
  labelKey: "errors.overrideNotFound",
  fallback: "This override no longer exists. Reload the page to see the current list.",
};

const ERROR_MESSAGES: Record<QuotaOverrideAction, Partial<Record<number, ClaimingMessage>>> = {
  create: {
    400: INVALID_REQUEST_ERROR,
    403: NOT_PERMITTED_ERROR,
    404: { labelKey: "errors.userNotFound", fallback: "No user matches that ID, email or phone number." },
    409: { labelKey: "errors.alreadyExists", fallback: "This user already has an override. Edit it from the table instead." },
  },
  update: {
    400: INVALID_REQUEST_ERROR,
    403: NOT_PERMITTED_ERROR,
    404: OVERRIDE_NOT_FOUND_ERROR,
  },
  delete: {
    403: NOT_PERMITTED_ERROR,
    404: OVERRIDE_NOT_FOUND_ERROR,
  },
};

/** Maps a failed quota-override request to a translatable message; backend text is never shown. */
export function quotaOverrideErrorMessage(error: unknown, action: QuotaOverrideAction): ClaimingMessage {
  const status = statusCodeOf(error);
  return (status && ERROR_MESSAGES[action][status]) || GENERIC_ERROR;
}
