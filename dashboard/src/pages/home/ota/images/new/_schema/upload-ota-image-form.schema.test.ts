/*
 * SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import {
  buildUploadOtaImageFormSchema,
  type UploadOtaImageFormValues,
} from "./upload-ota-image-form.schema";

const schema = buildUploadOtaImageFormSchema({
  firmwareFileRequired: "firmwareFileRequired",
  firmwareFileInvalidType: "firmwareFileInvalidType",
  nameRequired: "nameRequired",
  nameInvalid: "nameInvalid",
  versionRequired: "versionRequired",
  customFiletypeRequired: "customFiletypeRequired",
  customFiletypeInvalid: "customFiletypeInvalid",
});

function formValues(
  overrides?: Partial<UploadOtaImageFormValues>,
): UploadOtaImageFormValues {
  return {
    firmwareFiles: [new File(["x"], "host.bin")],
    name: "host-fw",
    version: "1.0.0",
    filetypeOption: "firmware",
    customFiletype: "",
    ...overrides,
  };
}

function customFiletypeError(values: UploadOtaImageFormValues) {
  const result = schema.safeParse(values);
  return result.error?.issues.find((issue) => issue.path[0] === "customFiletype")
    ?.message;
}

describe("upload OTA image schema: file type", () => {
  it("ignores custom text unless Other is chosen", () => {
    expect(customFiletypeError(formValues({ filetypeOption: "host" }))).toBeUndefined();
  });

  it("requires custom text for Other", () => {
    expect(customFiletypeError(formValues({ filetypeOption: "other" }))).toBe(
      "customFiletypeRequired",
    );
  });

  it("rejects custom text outside the allowed characters", () => {
    expect(
      customFiletypeError(
        formValues({ filetypeOption: "other", customFiletype: "my config" }),
      ),
    ).toBe("customFiletypeInvalid");
  });

  it("accepts valid custom text for Other", () => {
    expect(
      schema.safeParse(
        formValues({ filetypeOption: "other", customFiletype: "co_processor" }),
      ).success,
    ).toBe(true);
  });
});
