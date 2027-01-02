import type { ReactNode } from 'react';

export type Signal = { tone?: 'live' | 'warning'; content: ReactNode; title?: string };

/**
 * Workbench "今日概览" signal bar (prototype `.signal-bar`).
 * Mirrors P05 exactly: dot + label pairs, values wrapped in <strong>.
 */
export function SignalBar({
  signals,
  loading,
  error,
  onRetry,
}: {
  signals: Signal[];
  loading?: boolean;
  error?: string | null;
  onRetry?: () => void;
}) {
  if (loading) {
    return (
      <div className="signal-bar" aria-label="今日概览" aria-busy="true">
        {[86, 70, 76].map((w, i) => (
          <span className="signal-item" key={i}>
            <span className="skeleton skeleton-line" style={{ width: w, height: 11, margin: 0 }} />
          </span>
        ))}
      </div>
    );
  }
  if (error) {
    return (
      <div className="signal-bar" aria-label="今日概览" role="status">
        <span className="signal-item">
          <span className="dot dot-warning" />
          统计加载失败{error ? `：${error}` : ''}
        </span>
        {onRetry && (
          <button type="button" className="btn btn-ghost btn-sm" onClick={onRetry}>
            重试
          </button>
        )}
      </div>
    );
  }
  return (
    <div className="signal-bar" aria-label="今日概览">
      {signals.map((s, i) => (
        <span className="signal-item" key={i} title={s.title}>
          {s.tone && <span className={`dot dot-${s.tone}`} />}
          {s.content}
        </span>
      ))}
    </div>
  );
}
