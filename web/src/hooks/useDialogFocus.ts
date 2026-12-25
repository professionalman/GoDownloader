import { useEffect, useRef, useState, type RefObject } from 'react';

interface OpenDialog {
  element: RefObject<HTMLElement | null>;
  onEscape: RefObject<() => void>;
}

// All open dialogs, the one on top last. Only that one reacts to the keyboard.
const openDialogs: OpenDialog[] = [];

const FOCUSABLE = 'a[href], button, input, select, textarea, summary, [tabindex]';

function focusableElements(dialog: HTMLElement): HTMLElement[] {
  return [...dialog.querySelectorAll<HTMLElement>(FOCUSABLE)].filter(
    (element) => element.tabIndex >= 0 && !element.matches(':disabled') && (element.checkVisibility?.() ?? true),
  );
}

function keepFocusInside(dialog: HTMLElement, event: KeyboardEvent) {
  const elements = focusableElements(dialog);
  if (elements.length === 0) {
    event.preventDefault();
    dialog.focus();
    return;
  }
  const first = elements[0];
  const last = elements[elements.length - 1];
  const current = document.activeElement;
  const outside = !dialog.contains(current) || current === dialog;
  if (event.shiftKey && (outside || current === first)) {
    event.preventDefault();
    last.focus();
  } else if (!event.shiftKey && (outside || current === last)) {
    event.preventDefault();
    first.focus();
  }
}

function handleKeyDown(event: KeyboardEvent) {
  const dialog = openDialogs[openDialogs.length - 1];
  if (!dialog || event.defaultPrevented) return;
  if (event.key === 'Escape') {
    event.preventDefault();
    dialog.onEscape.current();
  } else if (event.key === 'Tab' && dialog.element.current) {
    keepFocusInside(dialog.element.current, event);
  }
}

/**
 * Keeps the keyboard inside a dialog while it is open and gives the focus back when it closes. Escape reaches only the
 * dialog on top. The dialog element needs tabIndex={-1}; focus starts on `initialFocus` or else on the dialog itself.
 */
export function useDialogFocus<T extends HTMLElement>(
  onEscape: () => void,
  initialFocus?: RefObject<HTMLElement | null>,
): RefObject<T | null> {
  const element = useRef<T>(null);
  const escape = useRef(onEscape);
  const [returnTo] = useState(() => document.activeElement);

  useEffect(() => {
    escape.current = onEscape;
  });

  useEffect(() => {
    const dialog: OpenDialog = { element, onEscape: escape };
    if (openDialogs.length === 0) window.addEventListener('keydown', handleKeyDown);
    openDialogs.push(dialog);
    const node = element.current;
    (initialFocus?.current ?? node)?.focus();

    return () => {
      openDialogs.splice(openDialogs.indexOf(dialog), 1);
      if (openDialogs.length === 0) window.removeEventListener('keydown', handleKeyDown);
      const focused = document.activeElement;
      if (!focused || focused === document.body || node?.contains(focused)) {
        (returnTo as HTMLElement | null)?.focus?.();
      }
    };
  }, [initialFocus, returnTo]);

  return element;
}
