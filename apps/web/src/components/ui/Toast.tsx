import { useUIStore } from '@/stores/ui';
import type { ToastItem } from '@/stores/ui';
import { Icon } from './Icon';
import type { IconName } from './Icon';

const ICONS: Record<string, IconName> = {
  success: 'check',
  error: 'warning',
  info: 'info',
  warning: 'warning',
};

export function ToastStack() {
  const toasts = useUIStore((s) => s.toasts);
  const remove = useUIStore((s) => s.remove);
  const politeToasts = toasts.filter((t) => t.kind !== 'error');
  const alertToasts = toasts.filter((t) => t.kind === 'error');

  const renderItem = (t: ToastItem) => (
    <div key={t.id} className={`toast toast-${t.kind} show`}>
      <span className="dot" />
      <Icon name={ICONS[t.kind] ?? 'info'} className="icon icon-sm" />
      <span>{t.message}</span>
      <button
        type="button"
        className="btn btn-ghost btn-sm"
        style={{ minHeight: 20, padding: '0 4px', marginLeft: 4 }}
        aria-label="关闭提示"
        onClick={() => remove(t.id)}
      >
        <Icon name="x" className="icon icon-sm" />
      </button>
    </div>
  );

  return (
    <div className="toast-stack">
      <div className="toast-group" role={politeToasts.length > 0 ? 'status' : undefined} aria-live="polite" aria-atomic="false">
        {politeToasts.map(renderItem)}
      </div>
      <div className="toast-group" role={alertToasts.length > 0 ? 'alert' : undefined} aria-live="assertive" aria-atomic="false">
        {alertToasts.map(renderItem)}
      </div>
    </div>
  );
}
