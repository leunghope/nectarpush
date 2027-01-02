import { useQuery } from '@tanstack/react-query';
import type { MessageStatus } from '@nectarpush/shared';
import { api, call } from '@/api/client';
import type { SendOutcomeInfo } from './sendMessage';

const pending = (status?: MessageStatus) => status === 'pending' || status === 'async_pending';

/** UUID 是已保存消息的稳定身份，内部 ID 暂未取得时也能追踪终态。 */
export function useSavedSendStatus(info: SendOutcomeInfo | null, enabled = true) {
  const uuid = info?.saved ? info.uuid : '';
  const query = useQuery({
    queryKey: ['message-status', uuid],
    queryFn: async ({ signal }) => {
      const data = await call<{ uuid: string; status: MessageStatus }>(
        api.GET('/api/messages/{uuid}/status', { params: { path: { uuid } }, signal }),
      );
      if (data.uuid !== uuid) throw new Error('消息身份不匹配，请重新查询');
      return data;
    },
    enabled: enabled && !!uuid && pending(info?.status),
    retry: false,
    refetchInterval: (query) => query.state.data && !pending(query.state.data.status) ? false : 2000,
  });
  return { status: query.data?.uuid === uuid ? query.data.status : undefined, isError: query.isError };
}
