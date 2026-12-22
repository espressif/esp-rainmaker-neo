/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import type { ClaimingConfig } from "@/api/claiming";
import {
  buildEnableClaimingFormSchema,
  enableClaimingFormDefaults,
  toClaimingConfig,
  type EnableClaimingFormValues,
} from "./enable-claiming-form.schema";

const MESSAGES = {
  maxNodesPerClaimantInvalid: "quota",
  positiveWholeNumber: "number",
  countryInvalid: "country",
  emailInvalid: "email",
  leafExceedsCA: "leaf",
};

const schema = buildEnableClaimingFormSchema(MESSAGES);

const EMPTY_CONFIG: ClaimingConfig = {
  mode: "",
  max_nodes_per_claimant: 0,
  subject: {},
  ca_common_name: "",
  ca_validity_years: 0,
  leaf_validity_years: 0,
};

const blankValues = (): EnableClaimingFormValues => enableClaimingFormDefaults(EMPTY_CONFIG);

function issuesOf(values: EnableClaimingFormValues): Record<string, string> {
  const result = schema.safeParse(values);
  if (result.success) {
    return {};
  }
  return Object.fromEntries(result.error.issues.map((issue) => [issue.path.join("."), issue.message]));
}

describe("enableClaimingFormDefaults", () => {
  it("defaults an unset mode to the only implemented one and leaves zero values blank", () => {
    expect(blankValues()).toMatchObject({ mode: "user_authenticated", max_nodes_per_claimant: "", ca_validity_years: "" });
  });

  it("prefills the stored configuration", () => {
    const values = enableClaimingFormDefaults({
      ...EMPTY_CONFIG,
      mode: "user_authenticated",
      max_nodes_per_claimant: 7,
      subject: { country: "IN", organization: "Example" },
      leaf_validity_years: 10,
    });
    expect(values).toMatchObject({ max_nodes_per_claimant: "7", country: "IN", organization: "Example", leaf_validity_years: "10" });
  });

  it("prefills a stored quota of 0, which blocks new claims", () => {
    expect(enableClaimingFormDefaults({ ...EMPTY_CONFIG, mode: "user_authenticated" })).toMatchObject({ max_nodes_per_claimant: "0" });
  });
});

describe("buildEnableClaimingFormSchema", () => {
  it("accepts an all-blank form, which takes every server default", () => {
    expect(issuesOf(blankValues())).toEqual({});
  });

  it("accepts a quota from 0 to 10000 and refuses anything else", () => {
    expect(issuesOf({ ...blankValues(), max_nodes_per_claimant: "0" })).toEqual({});
    expect(issuesOf({ ...blankValues(), max_nodes_per_claimant: "10000" })).toEqual({});
    expect(issuesOf({ ...blankValues(), max_nodes_per_claimant: "10001" })).toEqual({ max_nodes_per_claimant: "quota" });
    expect(issuesOf({ ...blankValues(), max_nodes_per_claimant: "-1" })).toEqual({ max_nodes_per_claimant: "quota" });
  });

  it("refuses a country that is not two letters and a malformed email", () => {
    expect(issuesOf({ ...blankValues(), country: "IND", email: "not-an-email" })).toEqual({ country: "country", email: "email" });
  });

  it("refuses a device validity longer than the CA validity, using defaults for blanks", () => {
    expect(issuesOf({ ...blankValues(), leaf_validity_years: "121" })).toEqual({ leaf_validity_years: "leaf" });
    expect(issuesOf({ ...blankValues(), ca_validity_years: "10", leaf_validity_years: "" })).toEqual({ leaf_validity_years: "leaf" });
    expect(issuesOf({ ...blankValues(), ca_validity_years: "10", leaf_validity_years: "10" })).toEqual({});
  });
});

describe("toClaimingConfig", () => {
  it("leaves out a blank quota, sends 0 for blank validities, drops blank subject attributes and upper-cases the country", () => {
    const config = toClaimingConfig({ ...blankValues(), country: "in", organization: "Example", leaf_validity_years: "10" });
    expect(config).toEqual({
      mode: "user_authenticated",
      subject: { country: "IN", organization: "Example" },
      ca_common_name: "",
      ca_validity_years: 0,
      leaf_validity_years: 10,
    });
  });

  it("sends a quota of 0", () => {
    expect(toClaimingConfig({ ...blankValues(), max_nodes_per_claimant: "0" })).toMatchObject({ max_nodes_per_claimant: 0 });
  });
});
