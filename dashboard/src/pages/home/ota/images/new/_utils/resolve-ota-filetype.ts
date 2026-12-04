/*
 * SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { OtaFiletypeOption } from "../_schema/upload-ota-image-form.schema";

/** Value the device's filetype lookup handler matches for host MCU images. */
export const OTA_HOST_FILETYPE = "host_fw";

/**
 * Maps the form's file type choice to the job's `rmng_ota.filetype`: ("firmware", _) -> undefined, ("host", _) -> "host_fw", ("other", "my_config") -> "my_config".
 */
export function resolveOtaFiletype(
  option: OtaFiletypeOption,
  customFiletype: string,
): string | undefined {
  if (option === "host") {
    return OTA_HOST_FILETYPE;
  }
  if (option === "other") {
    return customFiletype || undefined;
  }
  return undefined;
}
