/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import type { QuotaOverride } from "@/api/claiming";
import {
  clampPageIndex,
  filterQuotaOverrides,
  quotaOverrideErrorMessage,
  slicePage,
  sortQuotaOverrides,
  toQuotaOverrideTarget,
} from "./quota-overrides.utils";

const override = (user_id: string, user_name: string, max_nodes: number): QuotaOverride => ({
  user_id,
  user_name,
  max_nodes,
  updated_at: 0,
});

const ROWS = [
  override("u-1", "alice@example.com", 5),
  override("u-2", "bob@example.com", 50),
  override("u-3", "", 0),
];

describe("filterQuotaOverrides", () => {
  it("returns every row for an empty term", () => {
    expect(filterQuotaOverrides(ROWS, { field: "user_id", value: "  " })).toEqual(ROWS);
  });

  it("matches user names case-insensitively by substring", () => {
    expect(filterQuotaOverrides(ROWS, { field: "user_name", value: "ALICE" })).toEqual([ROWS[0]]);
  });

  it("matches user IDs by substring", () => {
    expect(filterQuotaOverrides(ROWS, { field: "user_id", value: "u-" })).toHaveLength(3);
  });

  it("matches the quota exactly, so 5 does not match 50", () => {
    expect(filterQuotaOverrides(ROWS, { field: "max_nodes", value: "5" })).toEqual([ROWS[0]]);
    expect(filterQuotaOverrides(ROWS, { field: "max_nodes", value: "0" })).toEqual([ROWS[2]]);
  });

  it("matches nothing for a non-numeric quota term", () => {
    expect(filterQuotaOverrides(ROWS, { field: "max_nodes", value: "five" })).toEqual([]);
  });
});

describe("sortQuotaOverrides", () => {
  it("orders by user name, then user ID, with nameless rows last", () => {
    const rows = [
      override("u-9", "", 1),
      override("u-5", "bob@example.com", 1),
      override("u-4", "alice@example.com", 1),
      override("u-1", "", 1),
    ];
    expect(sortQuotaOverrides(rows).map((row) => row.user_id)).toEqual(["u-4", "u-5", "u-1", "u-9"]);
  });
});

describe("paging", () => {
  it("slices the requested page", () => {
    expect(slicePage([1, 2, 3, 4, 5], 1, 2)).toEqual([3, 4]);
  });

  it("clamps a page index past the end to the last page", () => {
    expect(clampPageIndex(3, 41, 20)).toBe(2);
    expect(clampPageIndex(2, 40, 20)).toBe(1);
    expect(clampPageIndex(1, 0, 20)).toBe(0);
  });
});

describe("toQuotaOverrideTarget", () => {
  it("sends a user name in user_name only, trimmed", () => {
    expect(toQuotaOverrideTarget("user_name", " alice@example.com ")).toEqual({ user_name: "alice@example.com" });
  });

  it("sends a user ID in user_id only, even when it looks like a user name", () => {
    expect(toQuotaOverrideTarget("user_id", "a@b")).toEqual({ user_id: "a@b" });
  });
});

describe("quotaOverrideErrorMessage", () => {
  const failure = (status: number) => new Error(`Request failed with status code ${status}: {"message":"x"}`);

  it("reads 404 as an unknown user on create and a missing override otherwise", () => {
    expect(quotaOverrideErrorMessage(failure(404), "create").labelKey).toBe("errors.userNotFound");
    expect(quotaOverrideErrorMessage(failure(404), "update").labelKey).toBe("errors.overrideNotFound");
    expect(quotaOverrideErrorMessage(failure(404), "delete").labelKey).toBe("errors.overrideNotFound");
  });

  it("reads 409 on create as an existing override", () => {
    expect(quotaOverrideErrorMessage(failure(409), "create").labelKey).toBe("errors.alreadyExists");
  });

  it("falls back to generic copy for anything unrecognised", () => {
    expect(quotaOverrideErrorMessage(failure(500), "create").labelKey).toBe("errors.generic");
    expect(quotaOverrideErrorMessage(new Error("network down"), "delete").labelKey).toBe("errors.generic");
    expect(quotaOverrideErrorMessage("boom", "update").labelKey).toBe("errors.generic");
  });
});
