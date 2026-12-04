/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { OTA_HOST_FILETYPE } from "../../new/_utils/resolve-ota-filetype";
import type { OtaImageFiletypeCellProps } from "./ota-image-filetype-cell.props";

/** Shows the image's OTA file type: undefined -> "Firmware (default)", "host_fw" -> "Host MCU", "my_config" -> "my_config". */
export function OtaImageFiletypeCell({ filetype, tagsLoaded }: OtaImageFiletypeCellProps) {
  const { t } = useTranslation("ota-images");
  const value = filetype?.trim();

  if (!tagsLoaded) {
    return null;
  }

  if (!value) {
    return (
      <span className="text-muted-foreground text-sm">
        {t("fields.filetype.options.firmware", "Firmware (default)")}
      </span>
    );
  }

  if (value === OTA_HOST_FILETYPE) {
    return <span className="text-sm">{t("fields.filetype.options.host", "Host MCU")}</span>;
  }

  return <span className="text-sm">{value}</span>;
}
