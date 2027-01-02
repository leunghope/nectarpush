import { useCallback } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import type { MessagePageData, MessageStatus } from '@nectarpush/shared';
import { api, ApiError, call, sendResult } from '@/api/client';
import { errMessage } from '@/lib/errors';
import { toast, useUIStore } from '@/stores/ui';

export type SendOutcomeInfo = {
  saved: boolean;
  uuid: string;
  status: MessageStatus;
  detailId: number | null;
  message: string;
  /** Id of the acceptance toast created by this call, so only its own toast can be dismissed on settlement. */
  toastId?: number | null;
};

/** Emit an info toast and return the exact toast item id created by this call. */
function pushInfoToast(text: string): number | null {
  const before = new Set(useUIStore.getState().toasts.map((t) => t.id));
  toast.info(text);
  const added = useUIStore.getState().toasts.find((t) => !before.has(t.id));
  return added ? added.id : null;
}

/** Thrown for HTTP 200 + business failure; carries the persisted result for a detail link. */
export class SendFailure extends Error {
  info: SendOutcomeInfo;

  constructor(message: string, info: SendOutcomeInfo) {
    super(message);
    this.name = 'SendFailure';
    this.info = info;
  }
}

/** User-facing send error text with actionable guidance for known refusal codes. */
export function sendErrorMessage(err: unknown): string {
  const base = errMessage(err);
  if (err instanceof ApiError && err.code === 'ASYNC_NOT_ALLOWED') {
    return `${base}；请关闭「异步投递」改用同步投递，或联系管理员开启消息持久化。`;
  }
  return base;
}

/** The detail page uses the numeric id; the public UUID is never used as an admin URL. */
export const DETAIL_LOOKUP_PAGE_SIZE = 100;
export const DETAIL_LOOKUP_MAX_PAGES = 2;
export const DETAIL_LOOKUP_TIMEOUT_MS = 1200;

/**
 * Bounded lookup of the numeric id right after a saved send: at most
 * DETAIL_LOOKUP_MAX_PAGES pages of 100 rows (no unbounded pagination), and a
 * failed request stops immediately so the caller can fall back to UUID tracking.
 */
async function resolveDetailId(uuid: string, signal: AbortSignal): Promise<number | null> {
  for (let page = 1; page <= DETAIL_LOOKUP_MAX_PAGES; page += 1) {
    try {
      const data = await call<MessagePageData>(
        api.GET('/api/messages', {
          signal,
          params: { query: { page, page_size: DETAIL_LOOKUP_PAGE_SIZE } },
        }),
      );
      const found = data?.items?.find((item) => item.uuid === uuid);
      if (found) return found.id;
      const totalPages = data?.page?.total_pages ?? 0;
      if (page >= totalPages) break;
    } catch {
      return null;
    }
  }
  return null;
}

/** 辅助定位有时间上限，服务端已返回的发送结果不会被列表查询挂起。 */
async function boundedDetailId(uuid: string): Promise<number | null> {
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      resolveDetailId(uuid, controller.signal),
      new Promise<null>((resolve) => {
        timer = setTimeout(() => { controller.abort(); resolve(null); }, DETAIL_LOOKUP_TIMEOUT_MS);
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

export function useSendMessage() {
  const qc = useQueryClient();
  return useCallback(
    async (
      request: Parameters<typeof sendResult>[0],
      successText = '消息已发送',
    ): Promise<SendOutcomeInfo> => {
      const { success, data, message } = await sendResult(request);
      const saved = data.uuid !== 'unsaved';
      const status = data.status as MessageStatus;
      if (saved) void qc.invalidateQueries({ queryKey: ['messages'] });

      const info: SendOutcomeInfo = {
        saved,
        uuid: data.uuid,
        status,
        detailId: null,
        message: message ?? '',
      };
      const suffix = saved ? '' : '（未保存记录，不会出现在消息历史中）';

      if (!success || status === 'failed') {
        info.detailId = saved ? await boundedDetailId(data.uuid) : null;
        throw new SendFailure((message || '消息发送失败') + suffix, info);
      }

      switch (status) {
        case 'partial':
          toast.warning(
            saved ? '部分通道发送失败，请在消息详情中查看' : '部分通道发送失败' + suffix,
          );
          break;
        case 'pending':
          info.toastId = pushInfoToast('消息处理中，请稍后查看结果' + suffix);
          break;
        case 'async_pending':
          info.toastId = pushInfoToast('已提交异步发送，投递尚未完成' + suffix);
          break;
        case 'success':
          toast.success(successText + suffix);
          break;
        default:
          throw new SendFailure('未收到有效的发送状态' + suffix, info);
      }
      info.detailId = saved ? await boundedDetailId(data.uuid) : null;
      return info;
    },
    [qc],
  );
}
