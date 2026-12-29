import { Injectable } from '@nestjs/common';
import { PrismaService } from '../../prisma/prisma.service';
import { OptionsService } from '../options/options.service';
import { DeliveryService } from './delivery.service';
import { ApiError } from '../../common/errors';
import { decrypt } from '../../common/crypto';
import type { PushMessage } from '../../channels/adapter.interface';


export interface PushInput {
  title?: string;
  description?: string;
  short?: string;
  content?: string;
  desp?: string;
  url?: string;
  channel?: string;
  token?: string;
  to?: string;
  openid?: string;
  async?: string;
  render_mode?: string;
}

@Injectable()
export class PushService {

  constructor(
    private readonly prisma: PrismaService,
    private readonly options: OptionsService,
    private readonly delivery: DeliveryService,
  ) {}

  /** External push: /push/:username. Token semantics per FEATURE_MATRIX F. */
  async push(username: string, input: PushInput): Promise<{ success: boolean; message: string; data: { uuid: string } }> {
    const user = await this.prisma.user.findFirst({ where: { username, deletedAt: null } });
    if (!user) throw new ApiError('USER_NOT_FOUND', '用户不存在');
    if (user.status === 'disabled') throw new ApiError('USER_DISABLED', '用户已被封禁');

    // async is a request-level capability check: it depends only on the
    // user's persistence permission, so it is validated before channel
    // resolution (a user without channels still gets the precise code).
    if (input.async === 'true' && !(user.allowSaveMessage && this.options.getBool('MessagePersistenceEnabled'))) {
      throw new ApiError('ASYNC_NOT_ALLOWED', '异步发送消息需要用户具备消息持久化的权限');
    }

    const description = input.description ?? input.short;
    const content = input.content ?? input.desp;
    const to = input.to ?? input.openid ?? '';

    const channelName = input.channel?.trim() || user.defaultChannel || 'email';

    // Resolve target channel (for channel-level token check).
    const channelRow = await this.prisma.channel.findFirst({
      where: { ownerId: user.id, name: channelName },
    });
    if (!channelRow && !to) {
      throw new ApiError('CHANNEL_NOT_FOUND', `无效的渠道名称：${channelName}`);
    }

    // Two-level token: required when either user token or channel token is set.
    const userToken = user.accessToken ? decrypt(user.accessToken) : null;
    const channelToken = channelRow?.accessToken ? decrypt(channelRow.accessToken) : null;
    const required = Boolean(userToken || channelToken);
    const provided = input.token?.trim() || '';
    if (required && !provided) {
      throw new ApiError('TOKEN_REQUIRED', '通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌');
    }
    if (required && provided !== userToken && provided !== channelToken) {
      throw new ApiError('INVALID_TOKEN', '无效的 token');
    }

    const renderMode = this.normalizeRenderMode(input.render_mode);
    const isAsync = input.async === 'true';

    const message: PushMessage = {
      ...(input.title ? { title: input.title } : {}),
      ...(description !== undefined ? { description } : {}),
      ...(content !== undefined ? { content } : {}),
      ...(input.url ? { url: input.url } : {}),
      renderMode,
    };

    const outcome = await this.delivery.sendSelected({
      ownerId: user.id,
      username: user.username,
      allowSendEmailToOthers: user.allowSendEmailToOthers,
      allowSaveMessage: user.allowSaveMessage,
      message,
      to: channelName,
      async: isAsync,
      persist: user.allowSaveMessage && this.options.getBool('MessagePersistenceEnabled'),
    }, channelRow, to);

    return {
      success: outcome.status !== 'failed',
      message: outcome.message,
      data: { uuid: outcome.uuid },
    };
  }

  private normalizeRenderMode(mode?: string): 'markdown' | 'code' | 'raw' {
    if (mode === 'code' || mode === 'raw') return mode;
    return 'markdown';
  }
}
