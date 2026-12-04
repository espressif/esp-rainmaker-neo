/*
 * SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import { resolveOtaFiletype } from "./resolve-ota-filetype";

describe("resolveOtaFiletype", () => {
  it("sends no filetype for firmware, even with leftover custom text", () => {
    expect(resolveOtaFiletype("firmware", "my_config")).toBeUndefined();
  });

  it("sends the standard host filetype for host MCU images", () => {
    expect(resolveOtaFiletype("host", "")).toBe("host_fw");
  });

  it("sends the custom text for other", () => {
    expect(resolveOtaFiletype("other", "my_config")).toBe("my_config");
  });

  it("sends no filetype for other with empty text", () => {
    expect(resolveOtaFiletype("other", "")).toBeUndefined();
  });
});
