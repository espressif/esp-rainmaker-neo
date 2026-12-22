/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import type { ClaimingConfigResponse } from "@/api/claiming";
import { enableClaimingErrorMessage, hasCAKeyMismatch, isClaimingActive } from "./claiming-config.utils";

const response = (mode: string, ca_minted: boolean, ca_matches_key: boolean): ClaimingConfigResponse => ({
  config: { mode, max_nodes_per_claimant: 0, subject: {}, ca_common_name: "", ca_validity_years: 0, leaf_validity_years: 0 },
  ca_minted,
  ca_matches_key,
});

describe("isClaimingActive", () => {
  it("needs both a mode and a CA the current signing key minted", () => {
    expect(isClaimingActive(response("user_authenticated", true, true))).toBe(true);
    expect(isClaimingActive(response("user_authenticated", false, false))).toBe(false);
    expect(isClaimingActive(response("  ", true, true))).toBe(false);
  });

  it("is off with a CA left by an earlier install, so Replace CA stays reachable", () => {
    expect(isClaimingActive(response("user_authenticated", true, false))).toBe(false);
  });
});

describe("hasCAKeyMismatch", () => {
  it("is true only for a published CA the signing key did not mint", () => {
    expect(hasCAKeyMismatch(response("user_authenticated", true, false))).toBe(true);
    expect(hasCAKeyMismatch(response("user_authenticated", true, true))).toBe(false);
    expect(hasCAKeyMismatch(response("user_authenticated", false, false))).toBe(false);
  });
});

describe("enableClaimingErrorMessage", () => {
  const failure = (status: number) => new Error(`Request failed with status code ${status}: {}`);

  it("reads 409 as a CA that no longer matches the signing key", () => {
    expect(enableClaimingErrorMessage(failure(409)).labelKey).toBe("enable.errors.caKeyMismatch");
  });

  it("reads 400 as a rejected configuration and anything else as generic", () => {
    expect(enableClaimingErrorMessage(failure(400)).labelKey).toBe("enable.errors.invalidConfig");
    expect(enableClaimingErrorMessage(failure(500)).labelKey).toBe("errors.generic");
  });
});
