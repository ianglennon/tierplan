// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  cloneElement,
  isValidElement,
  type MouseEvent,
  type ReactElement,
  type ReactNode,
  useId,
  useState,
} from "react";

import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { toastInfo } from "@/lib/toast";
import { cn } from "@/lib/utils";

interface NeedsTooltipProps {
  // Why the action is unavailable. Absent means it is available: the child is
  // rendered as it is, with no tooltip.
  reason?: string;
  // The one control that is unavailable: a button, a switch or a menu item.
  children: ReactNode;
  // Keeps the control the same element whether there is a reason or not, for one whose reason
  // comes and goes as it is used. Without it a control that gains a reason is drawn anew: it
  // loses the focus, and giving the focus back opens the tooltip unasked.
  steady?: boolean;
}

interface ChildProps {
  className?: string;
  onClick?: (event: MouseEvent<HTMLElement>) => void;
}

// NeedsTooltip wraps an action the user may see but not use (D-19). The control
// gets aria-disabled="true" and not the disabled attribute, so it stays in the
// tab order and the reason opens on keyboard focus as well as on hover. It looks
// disabled, ignores activation, and has the reason as its aria-describedby text.
// Because touch has no hover, a tap or click shows the same reason as a toast. A
// reason is never the only sign that the control is unavailable: it also looks
// it.
export function NeedsTooltip({ reason, children, steady = false }: NeedsTooltipProps) {
  const reasonId = useId();
  // Whether the pointer or the focus asked for the tooltip, for a steady control only.
  const [asked, setAsked] = useState(false);
  if (!isValidElement(children) || (!reason && !steady)) return <>{children}</>;
  const child = children as ReactElement<ChildProps>;

  function activate(event: MouseEvent<HTMLElement>) {
    event.preventDefault();
    event.stopPropagation();
    toastInfo(reason ?? "");
  }

  return (
    <>
      <Tooltip {...(steady && { open: Boolean(reason) && asked, onOpenChange: setAsked })}>
        <TooltipTrigger asChild>
          {reason
            ? cloneElement(child, {
                "aria-disabled": true,
                "aria-describedby": reasonId,
                onClick: activate,
                className: cn(child.props.className, "cursor-not-allowed opacity-50"),
              } as ChildProps)
            : child}
        </TooltipTrigger>
        {reason ? <TooltipContent>{reason}</TooltipContent> : null}
      </Tooltip>
      {reason ? (
        <span id={reasonId} className="sr-only">
          {reason}
        </span>
      ) : null}
    </>
  );
}
