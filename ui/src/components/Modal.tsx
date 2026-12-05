import { useLayoutEffect, useRef, type ReactNode } from "react";

const TABBABLE = 'button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), a[href], [tabindex]:not([tabindex="-1"])';

export function Modal({ titleId, className, children, onClose, restoreFocus }: {
  titleId: string;
  className: string;
  children: ReactNode;
  onClose: () => void;
  restoreFocus?: (trigger: HTMLElement | null) => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = ref.current!;
    const trigger = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    if (dialog.showModal) dialog.showModal();
    else dialog.setAttribute("open", "");
    dialog.querySelector<HTMLElement>(TABBABLE)?.focus();
    return () => {
      dialog.close?.();
      if (restoreFocus) restoreFocus(trigger);
      else if (trigger?.isConnected) trigger.focus();
    };
  }, [restoreFocus]);

  return (
    <dialog
      ref={ref}
      className={className}
      aria-labelledby={titleId}
      aria-modal="true"
      onCancel={(event) => { event.preventDefault(); onClose(); }}
      onKeyDown={(event) => {
        if (event.defaultPrevented) return;
        if (event.key === "Escape") {
          event.preventDefault();
          onClose();
        } else if (event.key === "Tab") {
          const controls = [...event.currentTarget.querySelectorAll<HTMLElement>(TABBABLE)];
          const first = controls[0];
          const last = controls[controls.length - 1];
          if (event.shiftKey && document.activeElement === first) {
            event.preventDefault();
            last?.focus();
          } else if (!event.shiftKey && document.activeElement === last) {
            event.preventDefault();
            first?.focus();
          }
        }
      }}
    >
      {children}
    </dialog>
  );
}
