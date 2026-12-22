/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useFormContext } from "react-hook-form";
import {
  FormControl,
  FormField,
  FormItem,
  FormMessage,
  Input,
} from "@espressif/dashboard-ui-components/components";
import type { EnableClaimingFormValues } from "../../enable-claiming-form.schema";
import type { ConfigTextFieldProps } from "./config-text-field.props";

/** One optional field of the claiming configuration; blank leaves the server default in place. */
export default function ConfigTextField({
  name,
  label,
  placeholder,
  hint,
  numeric = false,
  disabled = false,
}: ConfigTextFieldProps) {
  const { control } = useFormContext<EnableClaimingFormValues>();

  return (
    <FormField
      control={control}
      name={name}
      render={({ field, fieldState }) => (
        <FormItem>
          <FormControl>
            <Input
              {...field}
              autoComplete="off"
              type={numeric ? "number" : "text"}
              inputMode={numeric ? "numeric" : undefined}
              min={numeric ? 1 : undefined}
              step={numeric ? 1 : undefined}
              label={label}
              placeholder={placeholder}
              hintContent={hint}
              disabled={disabled}
              error={!!fieldState.error}
            />
          </FormControl>
          <FormMessage />
        </FormItem>
      )}
    />
  );
}
