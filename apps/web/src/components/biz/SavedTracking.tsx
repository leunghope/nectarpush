import { CopyButton } from '@/components/ui/CopyButton';

/**
 * Shown when a message was persisted but its internal numeric id could not be
 * resolved. Keeps the public UUID as usable tracking info and explains how to
 * find the record without pretending UUID is a keyword or detail URL.
 */
export function TrackingFallback({ uuid }: { uuid: string }) {
  return (
    <div style={{ marginTop: 6 }}>
      <div>
        消息已保存，公开 UUID：<span className="mono">{uuid}</span>{' '}
        <CopyButton value={uuid} showLabel={false} />
      </div>
      <div>暂未定位到内部消息 ID；请在消息列表中按标题、描述或内容查找（关键词搜索不支持 UUID）。</div>
    </div>
  );
}
