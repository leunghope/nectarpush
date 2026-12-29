import type { ChannelGuide, ConfigField } from '@nectarpush/shared';
import { Switch } from '@/components/ui/Field';
import { Icon } from '@/components/ui/Icon';

/** A checkbox option rendered by ConfigControl (static enum or live candidates). */
type ConfigOption = { value: string; label: string };

/**
 * Single dynamic config control derived from a ConfigField descriptor.
 * `dynamicOptions` feeds fields whose `options_source` is `channels` (e.g. the
 * group channel's child list) with the user's live channel list; it is
 * `undefined` while that list is still loading.
 */
export function ConfigControl({
  field,
  value,
  onChange,
  id,
  dynamicOptions,
  selfId,
}: {
  field: ConfigField;
  value: string;
  onChange: (v: string) => void;
  id?: string;
  dynamicOptions?: { id: number; name: string; type: string; enabled: boolean }[];
  /** The channel being edited; never offered as its own child. */
  selfId?: number;
}) {
  const isSecretPlaceholder = field.secret && value === '******';
  const v = isSecretPlaceholder ? '' : value ?? '';

  switch (field.type) {
    case 'boolean':
      return (
        <div className="checkbox-row">
          <Switch checked={v === 'true'} onChange={(b) => onChange(b ? 'true' : 'false')} label={v === 'true' ? '开启' : '关闭'} />
        </div>
      );
    case 'select':
      return (
        <select id={id} className="select" value={v} onChange={(e) => onChange(e.target.value)}>
          <option value="">请选择</option>
          {(field.options ?? []).map((o) => (
            <option key={o} value={o}>
              {o}
            </option>
          ))}
        </select>
      );
    case 'multiselect': {
      const selected = v ? v.split(',').filter(Boolean) : [];
      const toggle = (opt: string) => {
        const set = new Set(selected);
        if (set.has(opt)) set.delete(opt);
        else set.add(opt);
        onChange([...set].join(','));
      };
      let options: ConfigOption[];
      if (field.options_source === 'channels') {
        // Candidates = the user's own channels, minus itself and other groups
        // (a group of groups would need cycle handling we do not support).
        const selectable = (dynamicOptions ?? []).filter((c) => c.id !== selfId && c.type !== 'group');
        options = selectable.map((c) => ({
          value: String(c.id),
          label: `${c.name} · ${c.type}${c.enabled ? '' : '（已停用）'}`,
        }));
        if (!dynamicOptions) {
          // Still loading: keep stored ids visible without calling them stale.
          options = selected.map((s) => ({ value: s, label: s }));
        } else {
          const known = new Set(options.map((o) => o.value));
          for (const s of selected) {
            if (!known.has(s)) options.push({ value: s, label: `${s}（已失效）` });
          }
        }
      } else {
        options = (field.options ?? []).map((o) => ({ value: o, label: o }));
      }
      return (
        <div className="checkbox-group" id={id} role="group" aria-label={field.label}>
          {options.map((o) => (
            <label key={o.value} className="checkbox-row">
              <input type="checkbox" checked={selected.includes(o.value)} onChange={() => toggle(o.value)} /> {o.label}
            </label>
          ))}
          {options.length === 0 && (
            <span style={{ opacity: 0.7 }}>暂无可选通道，请先新建其他通道</span>
          )}
        </div>
      );
    }
    case 'textarea':
      return <textarea id={id} className="textarea" rows={4} value={v} onChange={(e) => onChange(e.target.value)} placeholder={field.placeholder ?? ''} />;
    case 'number':
      return <input id={id} type="number" className="input" value={v} onChange={(e) => onChange(e.target.value)} placeholder={field.placeholder ?? ''} />;
    case 'password':
      return (
        <input
          id={id}
          type="password"
          className="input"
          value={v}
          onChange={(e) => onChange(e.target.value)}
          placeholder={isSecretPlaceholder ? '****** （已配置，留空保持不变）' : field.placeholder ?? ''}
          autoComplete="new-password"
        />
      );
    default:
      return <input id={id} className="input" value={v} onChange={(e) => onChange(e.target.value)} placeholder={field.placeholder ?? ''} />;
  }
}

/** 协议指引：后端 guides.ts 是唯一来源，这里只负责排版。 */
export function ChannelGuideBlock({ guide, name }: { guide: ChannelGuide; name: string }) {
  return (
    <section className="channel-guide" aria-label={`${name} 配置指引`}>
      <div className="channel-guide-head">
        <Icon name="info" className="icon-sm" />
        <strong>{name} 配置指引</strong>
      </div>
      <p className="channel-guide-summary">{guide.summary}</p>
      {(guide.steps?.length ?? 0) > 0 && (
        <ol className="channel-guide-steps">
          {guide.steps?.map((step) => (
            <li key={step}>{step}</li>
          ))}
        </ol>
      )}
      {(guide.links?.length ?? 0) > 0 && (
        <div className="channel-guide-links">
          {guide.links?.map((l) => (
            <a key={l.url} href={l.url} target="_blank" rel="noreferrer" className="table-link">
              {l.label}
              <Icon name="external" className="icon-xs" />
            </a>
          ))}
        </div>
      )}
      {guide.note && <p className="channel-guide-note">{guide.note}</p>}
    </section>
  );
}
