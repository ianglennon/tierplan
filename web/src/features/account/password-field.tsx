// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Eye, EyeOff } from "lucide-react";
import { type ReactNode, useState } from "react";
import { Field, FieldDescription, FieldError, FieldLabel } from "@/components/ui/field";
import {
  InputGroup,
  InputGroupAddon,
  InputGroupButton,
  InputGroupInput,
} from "@/components/ui/input-group";

export interface PasswordFieldProps {
  id: string;
  name: string;
  label: string;
  helper?: string;
  error?: string;
  autoComplete: "current-password" | "new-password";
  showLabel: string;
  hideLabel: string;
  inputProps: object;
}

// PasswordField is a labelled password input with its own show/hide toggle. The
// control gets aria-invalid and an aria-describedby naming the helper and,
// while there is one, the error (UI-SPEC "Forms").
export function PasswordField({
  id,
  name,
  label,
  helper,
  error,
  autoComplete,
  showLabel,
  hideLabel,
  inputProps,
}: PasswordFieldProps) {
  const [shown, setShown] = useState(false);
  const helperId = `${id}-helper`;
  const errorId = `${id}-error`;
  const describedBy = [helper ? helperId : null, error ? errorId : null].filter(Boolean).join(" ");
  let toggleIcon: ReactNode = <Eye aria-hidden="true" />;
  if (shown) toggleIcon = <EyeOff aria-hidden="true" />;
  return (
    <Field data-invalid={error ? true : undefined}>
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <InputGroup className="h-11 md:h-8">
        <InputGroupInput
          id={id}
          name={name}
          {...inputProps}
          type={shown ? "text" : "password"}
          autoComplete={autoComplete}
          aria-invalid={Boolean(error)}
          aria-describedby={describedBy || undefined}
          className="h-full"
        />
        <InputGroupAddon align="inline-end">
          <InputGroupButton
            size="icon-xs"
            aria-label={shown ? hideLabel : showLabel}
            onClick={() => setShown((v) => !v)}
          >
            {toggleIcon}
          </InputGroupButton>
        </InputGroupAddon>
      </InputGroup>
      {helper ? <FieldDescription id={helperId}>{helper}</FieldDescription> : null}
      {error ? <FieldError id={errorId}>{error}</FieldError> : null}
    </Field>
  );
}
