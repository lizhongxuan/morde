import { useCallback, useEffect, useRef } from 'react';
import type { ReactNode } from 'react';
import { useModalNoticeTarget } from '../app/toast';

export function Modal({ title, children, onClose, focusFirstField = false, closeDisabled = false }: {
  title: string; children: ReactNode; onClose: () => void; focusFirstField?: boolean; closeDisabled?: boolean;
}) {
  const ref = useRef<HTMLDivElement>(null);
  useModalNoticeTarget(ref);
  const close = useCallback(() => { if (!closeDisabled) onClose(); }, [closeDisabled, onClose]);
  const closeRef = useRef(close);
  useEffect(() => { closeRef.current = close; }, [close]);
  useEffect(() => {
    const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const focusable = () => Array.from(ref.current?.querySelectorAll<HTMLElement>('a[href], button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), summary, [tabindex]:not([tabindex="-1"])') ?? []).filter((element) => !element.closest('[hidden], details:not([open]) > :not(summary)'));
    const items = focusable();
    const initialField = focusFirstField ? items.find((item) => item.matches('input, select, textarea')) : undefined;
    (initialField ?? items[0] ?? ref.current)?.focus();
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        closeRef.current();
        return;
      }
      if (event.key !== 'Tab') return;
      const items = focusable();
      const first = items[0];
      const last = items.at(-1);
      if (!first || !last) {
        event.preventDefault();
        ref.current?.focus();
      } else if (!ref.current?.contains(document.activeElement)) {
        event.preventDefault();
        (event.shiftKey ? last : first).focus();
      } else if (event.shiftKey && document.activeElement === first) {
        event.preventDefault();
        last.focus();
      } else if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault();
        first.focus();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('keydown', onKeyDown);
      if (previousFocus?.isConnected) previousFocus.focus();
    };
  }, [focusFirstField]);

  return <div className="modal-backdrop" onMouseDown={(event) => { if (event.target === event.currentTarget) close(); }}>
    <section ref={ref} tabIndex={-1} className="modal-card" role="dialog" aria-modal="true" aria-labelledby="modal-title">
      <header className="modal-header"><h2 id="modal-title">{title}</h2><button type="button" className="icon-button" aria-label="关闭" onClick={close} disabled={closeDisabled}>×</button></header>
      {children}
    </section>
  </div>;
}
