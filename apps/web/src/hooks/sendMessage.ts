import { useCallback } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { sendResult } from '@/api/client';
import { toast } from '@/stores/ui';

export function useSendMessage() {
  const qc = useQueryClient();
  return useCallback(async (request: Parameters<typeof sendResult>[0], successText = '消息已发送') => {
    const { success, data, message } = await sendResult(request);
    const saved = data.uuid !== 'unsaved';
    if (saved) void qc.invalidateQueries({ queryKey: ['messages'] });
    const suffix = saved ? '' : '（未保存记录）';
    if (!success || data.status === 'failed') {
      throw new Error((message || '消息发送失败') + suffix);
    }
    switch (data.status) {
      case 'partial':
        toast.warning('部分通道发送失败' + (saved ? '，请在消息详情中查看' : suffix));
        break;
      case 'pending':
      case 'async_pending':
        toast.info('已提交异步发送' + suffix);
        break;
      case 'success':
        toast.success(successText + suffix);
        break;
      default:
        throw new Error('未收到有效的发送状态');
    }
    return saved;
  }, [qc]);
}
