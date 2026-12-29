import { useQuery } from '@tanstack/react-query';
import type { ChannelListData } from '@nectarpush/shared';
import { api, call } from '@/api/client';

export function useBriefChannels(enabled = true) {
  return useQuery({
    queryKey: ['channels', 'brief'],
    queryFn: () => call<ChannelListData>(api.GET('/api/channels', { params: { query: { brief: true } } })),
    enabled,
  });
}
