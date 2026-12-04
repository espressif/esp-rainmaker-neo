/*
 * SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useFormContext, useWatch } from "react-hook-form";
import { Trans, useTranslation } from "react-i18next";
import {
  Alert,
  FormControl,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
  Link,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@espressif/dashboard-ui-components/components";
import { OtaImageTextField } from "../ota-image-text-field";
import type {
  OtaFiletypeOption,
  UploadOtaImageFormValues,
} from "../../_schema/upload-ota-image-form.schema";

const CUSTOM_FILETYPE_DOCS_URL =
  "https://docs.neo.rainmaker.espressif.com/docs/firmware/features/ota#custom-jobs-and-filetypes";

const DOCS_LINK_COMPONENTS = {
  docs: (
    <Link
      to={CUSTOM_FILETYPE_DOCS_URL}
      color="primary"
      variant="ghost"
      underline
      className="inline text-[length:inherit]"
    />
  ),
};

const FILETYPE_CHOICES: {
  value: OtaFiletypeOption;
  labelKey: string;
  fallback: string;
}[] = [
  {
    value: "firmware",
    labelKey: "ota-images:fields.filetype.options.firmware",
    fallback: "Firmware (default)",
  },
  {
    value: "host",
    labelKey: "ota-images:fields.filetype.options.host",
    fallback: "Host MCU",
  },
  {
    value: "other",
    labelKey: "ota-images:fields.filetype.options.other",
    fallback: "Other",
  },
];

/** OTA file type select, with a free-text input when "Other" is chosen. */
export function OtaImageFiletypeField() {
  const { t } = useTranslation("ota-images");
  const { control } = useFormContext<UploadOtaImageFormValues>();
  const filetypeOption = useWatch({ control, name: "filetypeOption" });

  return (
    <div className="flex flex-col gap-6">
      <FormField
        control={control}
        name="filetypeOption"
        render={({ field }) => (
          <FormItem>
            <FormLabel>{t("fields.filetype.label", "OTA file type")}</FormLabel>
            <Select value={field.value} onValueChange={field.onChange}>
              <FormControl>
                <SelectTrigger ref={field.ref} className="w-full">
                  <SelectValue />
                </SelectTrigger>
              </FormControl>
              <SelectContent>
                {FILETYPE_CHOICES.map((choice) => (
                  <SelectItem key={choice.value} value={choice.value}>
                    {t(choice.labelKey, choice.fallback)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <FormMessage />
          </FormItem>
        )}
      />
      {filetypeOption === "other" && (
        <>
          <OtaImageTextField
            name="customFiletype"
            required
            label={t("fields.customFiletype.label", "Custom file type")}
            placeholder={t("fields.customFiletype.placeholder", "e.g. my_config")}
            tooltip={t(
              "fields.customFiletype.tooltip",
              "Must match a filetype that the custom filetype lookup handler on the device accepts.",
            )}
          />
          <Alert
            type="warning"
            variant="soft"
            description={
              <Trans
                t={t}
                i18nKey="fields.customFiletype.warning"
                defaults="Make sure the firmware running ESP RainMaker Neo understands this filetype. See <docs>OTA custom jobs and filetypes</docs>."
                components={DOCS_LINK_COMPONENTS}
              />
            }
          />
        </>
      )}
    </div>
  );
}
