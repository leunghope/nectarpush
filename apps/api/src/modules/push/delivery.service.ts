import { Injectable, Logger, OnApplicationBootstrap, OnModuleDestroy } from '@nestjs/common';
import { PrismaService } from '../../prisma/prisma.service';
import { OptionsService } from '../options/options.service';
import { ChannelsService } from '../channels/channels.service';
import { getAdapter } from '../../channels/registry';
import { sseBroadcast } from '../../realtime/sse-hub';
import { ApiError } from '../../common/errors';
import { consumeRateLimit } from '../../common/rate-limit';
import { randomToken } from '../../common/crypto';
import type { AdapterCtx, PushMessage } from '../../channels/adapter.interface';
import { Channel } from '@prisma/client';

export const EMAIL_RE = /^[^@\s]+@[^@\s]+\.[^@\s]+$/;

export interface SendParams {
  ownerId: number;
  username: string;
  allowSendEmailToOthers: boolean;
  allowSaveMessage: boolean;
  message: PushMessage;
  /** channel name, '@all', or 'a|b' */
  to: string;
  /**
   * Recipient override for recipient-mode channels (D-08: email push to an
   * explicit mailbox). When set, it is passed to the adapter as ctx.overrideTo
   * and recorded as the message's `to` for display/audit.
   */
  overrideTo?: string;
  async: boolean;
  persist: boolean;
}

export interface SendOutcome {
  uuid: string;
  status: 'pending' | 'async_pending' | 'success' | 'partial' | 'failed';
  message: string;
}

interface DeliveryOutcome {
  channelId: number | null;
  channelName: string;
  status: 'success' | 'failed';
  latencyMs: number;
  error: string | null;
}

@Injectable()
export class DeliveryService implements OnApplicationBootstrap, OnModuleDestroy {
  private readonly pending = new Set<Promise<void>>();

  async onApplicationBootstrap() {
    const count = await this.prisma.message.count({
      where: { OR: [
        { status: { in: ['pending', 'async_pending'] } },
        { deliveries: { some: { status: 'pending' } } },
      ] },
    });
    if (count) this.logger.warn(`检测到 ${count} 条未完成消息，请人工核对，未自动补发`);
  }

  async onModuleDestroy() {
    if (!this.pending.size) return;
    let timer: NodeJS.Timeout | undefined;
    try {
      await Promise.race([
        Promise.allSettled([...this.pending]),
        new Promise<void>((resolve) => { timer = setTimeout(resolve, 10_000); }),
      ]);
      if (this.pending.size) this.logger.warn(`停机等待超时，仍有 ${this.pending.size} 条异步任务`);
    } finally {
      clearTimeout(timer);
    }
  }

  private readonly logger = new Logger('Delivery');

  constructor(
    private readonly prisma: PrismaService,
    private readonly options: OptionsService,
    private readonly channels: ChannelsService,
  ) {}

  private readonly audit = new Logger('EmailAudit');

  async sendSelected(params: SendParams, channelRow: Channel | null, to: string, pinned = false) {
    const channelName = params.to;
    const user = { id: params.ownerId, username: params.username, allowSendEmailToOthers: params.allowSendEmailToOthers };
    // D-08 收件人模式：目标通道为 email 且 to 为邮箱地址时，to 作为收件人
    // （overrideTo），通道选择即 channel/默认通道；其余情况 to 仍是通道选择器。
    // 门控与限流在发送前执行，返回规范错误信封，不依赖适配器 success:false。
    let overrideTo: string | undefined;
    let effectiveTo = to || channelName;
    const trimmedTo = to.trim();
    if (trimmedTo && EMAIL_RE.test(trimmedTo) && channelRow?.type === 'email') {
      overrideTo = trimmedTo;
      effectiveTo = channelName;
      const bound = (this.channels.decryptConfig(channelRow.config).account_id ?? '').trim();
      const isOther = overrideTo !== bound;
      const now = () => new Date().toISOString();
      if (isOther && !user.allowSendEmailToOthers) {
        this.audit.warn(
          `deny sender=${user.username}#${user.id} recipient=${overrideTo} channel=${channelName} reason=permission time=${now()}`,
        );
        throw new ApiError('FORBIDDEN', '管理员未允许向他人邮箱发送邮件');
      }
      if (isOther) {
        // 更严限流：按发送者（而非 IP）计桶，防获授权账号滥发。
        const retryAfter = consumeRateLimit('emailToOthers', `user:${user.id}`);
        if (retryAfter !== null) {
          this.audit.warn(
            `deny sender=${user.username}#${user.id} recipient=${overrideTo} channel=${channelName} reason=rate_limited retry_after=${retryAfter}s time=${now()}`,
          );
          throw new ApiError('RATE_LIMITED', `向他人邮箱发信过于频繁，请 ${retryAfter} 秒后再试`);
        }
      }
      this.audit.log(
        `send sender=${user.username}#${user.id} recipient=${overrideTo} channel=${channelName} to_others=${isOther} time=${now()}`,
      );
    }

    const outcome = await this.send({ ...params, to: effectiveTo, overrideTo }, pinned || overrideTo ? channelRow : null);
    if (overrideTo) {
      this.audit.log(
        `result sender=${user.username}#${user.id} recipient=${overrideTo} channel=${channelName} status=${outcome.status} time=${new Date().toISOString()}`,
      );
    }

    return outcome;
  }

  /** Full pipeline: resolve targets -> persist -> deliver -> aggregate -> SSE. */
  async send(params: SendParams, pinned: Channel | null = null): Promise<SendOutcome> {
    if (pinned && !pinned.enabled) throw new ApiError('CHANNEL_DISABLED', `渠道 ${pinned.name} 已被禁用`);
    const targets = pinned ? [pinned] : await this.resolveTargets(params.ownerId, params.to);
    const persist = this.canPersist(params);

    if (params.async && !persist) {
      throw new ApiError('ASYNC_NOT_ALLOWED', '异步发送消息需要用户具备消息持久化的权限');
    }

    const uuid = persist ? randomToken(16) : 'unsaved';
    const primary = targets[0];

    const messageRow = persist
      ? await this.prisma.message.create({
          data: {
            ownerId: params.ownerId,
            uuid,
            title: params.message.title ?? null,
            description: params.message.description ?? null,
            content: params.message.content ?? null,
            url: params.message.url ?? null,
            channelName: primary?.name ?? params.to,
            channelType: primary?.type ?? 'none',
            to: params.overrideTo ?? params.to,
            renderMode: params.message.renderMode ?? 'markdown',
            status: params.async ? 'async_pending' : 'pending',
            channelId: primary?.id ?? null,
          },
        })
      : null;
    if (messageRow) {
      sseBroadcast(
        {
          event: 'message.created',
          data: this.summaryOf(messageRow),
        },
        params.ownerId,
      );
    }

    if (params.async) {
      // Fire-and-forget for the HTTP response, but the persisted Message must
      // converge once delivery settles (AC-044): async_pending -> success/
      // partial/failed. Without the write-back the row stayed async_pending
      // forever even when every delivery succeeded (defect Q-03).
      const task = this.deliverAll(params, targets, messageRow?.id ?? null, uuid)
        .then((outcomes) => this.convergeAsync(messageRow?.id ?? null, outcomes))
        .catch(() => {
          this.logger.error(`async deliver failed: message_id=${messageRow?.id}`);
          return this.convergeAsync(messageRow?.id ?? null, null);
        });
      this.pending.add(task);
      void task.finally(() => this.pending.delete(task));
      return { uuid, status: 'async_pending', message: '' };
    }

    const outcomes = await this.deliverAll(params, targets, messageRow?.id ?? null, uuid);
    const status = this.aggregate(outcomes);
    if (messageRow) {
      await this.prisma.message.update({ where: { id: messageRow.id }, data: { status } });
    }
    const failMsg = outcomes.find((o) => o.status === 'failed')?.error ?? '';
    return { uuid, status, message: status === 'failed' ? failMsg : '' };
  }

  /**
   * Persist the final status of an asynchronous send. `outcomes === null` means
   * the background pipeline threw, which must surface as `failed` rather than
   * leaving the row stuck in `async_pending`.
   */
  private async convergeAsync(
    messageId: number | null,
    outcomes: DeliveryOutcome[] | null,
  ): Promise<void> {
    if (messageId === null) return;
    const status = outcomes === null ? 'failed' : this.aggregate(outcomes);
    try {
      await this.prisma.message.update({ where: { id: messageId }, data: { status } });
    } catch {
      this.logger.error(`async status write-back failed: message_id=${messageId}`);
    }
  }

  private async resolveTargets(ownerId: number, to: string): Promise<Channel[]> {
    const all = await this.prisma.channel.findMany({ where: { ownerId }, orderBy: { id: 'asc' } });
    if (to === '@all') {
      const enabled = all.filter((c) => c.enabled);
      if (enabled.length === 0) throw new ApiError('CHANNEL_NOT_FOUND', '没有启用的渠道');
      return enabled;
    }
    const names = to.split('|').map((s) => s.trim()).filter(Boolean);
    const picked: Channel[] = [];
    for (const name of names) {
      const ch = all.find((c) => c.name === name);
      if (!ch) throw new ApiError('CHANNEL_NOT_FOUND', `无效的渠道名称：${name}`);
      if (!ch.enabled) throw new ApiError('CHANNEL_DISABLED', `渠道 ${name} 已被禁用`);
      picked.push(ch);
    }
    return picked;
  }

  /**
   * Retry the failed delivery rows of an existing message in place: each row is
   * re-sent and updated (pending -> success/failed), no new message is created.
   * Rows whose channel was deleted are returned as failed and left untouched.
   */
  async retryDeliveries(
    messageId: number,
    params: SendParams,
    rows: Array<{ id: number; channelId: number | null; channelName: string }>,
  ): Promise<DeliveryOutcome[]> {
    const outcomes: DeliveryOutcome[] = [];
    for (const row of rows) {
      const started = Date.now();
      const channel =
        row.channelId === null
          ? null
          : await this.prisma.channel.findFirst({
              where: { id: row.channelId, ownerId: params.ownerId },
            });
      if (!channel) {
        outcomes.push({
          channelId: row.channelId,
          channelName: row.channelName,
          status: 'failed',
          latencyMs: 0,
          error: '原通道已删除，无法重试',
        });
        continue;
      }
      const claim = await this.prisma.messageDelivery.updateMany({
        where: { id: row.id, messageId, status: 'failed' },
        data: { status: 'pending', error: null },
      });
      if (!claim.count) continue;
      const r = await this.sendViaAdapter(params, channel, '');
      const latencyMs = Date.now() - started;
      const status: 'success' | 'failed' = r.ok ? 'success' : 'failed';
      const error = r.ok ? null : (r.err ?? '发送失败');
      const updated = await this.prisma.messageDelivery.update({
        where: { id: row.id },
        data: { status, latencyMs, error },
      });
      sseBroadcast(
        { event: 'delivery.updated', data: this.deliveryView(updated, messageId) },
        params.ownerId,
      );
      outcomes.push({ channelId: channel.id, channelName: channel.name, status, latencyMs, error });
    }
    return outcomes;
  }

  private async deliverAll(
    params: SendParams,
    targets: Channel[],
    messageId: number | null,
    uuid: string,
  ): Promise<DeliveryOutcome[]> {
    const outcomes: DeliveryOutcome[] = [];
    for (const ch of targets) {
      outcomes.push(...(await this.deliverOne(params, ch, messageId, uuid)));
    }
    return outcomes;
  }

  /** One target channel -> one or more delivery rows (a group fans out). */
  private async deliverOne(
    params: SendParams,
    channel: Channel,
    messageId: number | null,
    uuid: string,
  ): Promise<DeliveryOutcome[]> {
    if (channel.type === 'group') return this.deliverGroup(params, channel, messageId, uuid);
    return [await this.deliverChannel(params, channel, messageId, uuid)];
  }

  /**
   * Group fan-out: one delivery row per child channel so the detail page can
   * show every member's own status/latency/error. Missing children keep a
   * failed row (channel_id null) and the group itself no longer gets a
   * summary row.
   */
  private async deliverGroup(
    params: SendParams,
    group: Channel,
    messageId: number | null,
    uuid: string,
  ): Promise<DeliveryOutcome[]> {
    const childIds = this.channels.groupChildIds(group);
    if (childIds.length === 0) {
      return [await this.failDelivery(params, messageId, group.id, group.name, '群组未配置子通道')];
    }
    const children = await this.prisma.channel.findMany({
      where: { id: { in: childIds }, ownerId: params.ownerId },
    });
    const byId = new Map(children.map((c) => [c.id, c]));
    const outcomes: DeliveryOutcome[] = [];
    for (const id of childIds) {
      const child = byId.get(id);
      if (!child) {
        outcomes.push(
          await this.failDelivery(params, messageId, null, `已删除通道 #${id}`, '子通道已删除，无法投递'),
        );
        continue;
      }
      outcomes.push(await this.deliverChannel(params, child, messageId, uuid));
    }
    return outcomes;
  }

  private async deliverChannel(
    params: SendParams,
    channel: Channel,
    messageId: number | null,
    uuid: string,
  ): Promise<DeliveryOutcome> {
    const started = Date.now();
    const deliveryRow = messageId
      ? await this.prisma.messageDelivery.create({
          data: { messageId, channelId: channel.id, channelName: channel.name, status: 'pending' },
        })
      : null;

    const r = await this.sendViaAdapter(params, channel, uuid);
    const latencyMs = Date.now() - started;
    const status: 'success' | 'failed' = r.ok ? 'success' : 'failed';
    const error = r.ok ? null : (r.err ?? '发送失败');

    await this.finishDelivery(params, deliveryRow?.id ?? null, messageId, status, latencyMs, error);
    return { channelId: channel.id, channelName: channel.name, status, latencyMs, error };
  }

  private async failDelivery(
    params: SendParams,
    messageId: number | null,
    channelId: number | null,
    channelName: string,
    error: string,
  ): Promise<DeliveryOutcome> {
    if (messageId) {
      const row = await this.prisma.messageDelivery.create({
        data: { messageId, channelId, channelName, status: 'failed', latencyMs: 0, error },
      });
      sseBroadcast(
        { event: 'delivery.updated', data: this.deliveryView(row, messageId) },
        params.ownerId,
      );
    }
    return { channelId, channelName, status: 'failed', latencyMs: 0, error };
  }

  private async finishDelivery(
    params: SendParams,
    rowId: number | null,
    messageId: number | null,
    status: 'success' | 'failed',
    latencyMs: number,
    error: string | null,
  ): Promise<void> {
    if (rowId === null) return;
    const updated = await this.prisma.messageDelivery.update({
      where: { id: rowId },
      data: { status, latencyMs, error },
    });
    sseBroadcast(
      { event: 'delivery.updated', data: this.deliveryView(updated, messageId) },
      params.ownerId,
    );
  }

  private async sendViaAdapter(
    params: SendParams,
    channel: Channel,
    _uuid: string,
  ): Promise<{ ok: boolean; err?: string }> {
    const adapter = getAdapter(channel.type);
    if (!adapter) return { ok: false, err: `不支持的通道类型：${channel.type}` };
    if (!channel.enabled) return { ok: false, err: `渠道 ${channel.name} 已被禁用` };
    const cfg = this.channels.decryptConfig(channel.config);
    const ctx: AdapterCtx = {
      userId: params.ownerId,
      username: params.username,
      allowSendEmailToOthers: params.allowSendEmailToOthers,
      channelName: channel.name,
      overrideTo: params.overrideTo,
    };
    try {
      const r = await adapter.send(cfg, params.message, ctx);
      return { ok: r.success, err: r.message };
    } catch (e) {
      this.logger.warn(`adapter failed: channel_id=${channel.id}`);
      return { ok: false, err: (e as Error).message };
    }
  }

  private canPersist(params: SendParams): boolean {
    if (!params.allowSaveMessage) return false;
    return this.options.getBool('MessagePersistenceEnabled');
  }

  private aggregate(outcomes: DeliveryOutcome[]): 'success' | 'partial' | 'failed' {
    if (outcomes.length === 0) return 'failed';
    const ok = outcomes.filter((o) => o.status === 'success').length;
    if (ok === outcomes.length) return 'success';
    if (ok > 0) return 'partial';
    return 'failed';
  }

  private summaryOf(row: { id: number; uuid: string; title: string | null; channelName: string; channelType: string; to: string | null; status: string; createdAt: Date }) {
    return {
      id: row.id,
      uuid: row.uuid,
      title: row.title,
      channel_name: row.channelName,
      channel_type: row.channelType,
      to: row.to,
      status: row.status,
      created_at: row.createdAt.toISOString(),
    };
  }

  private deliveryView(row: { id: number; channelId: number | null; channelName: string; status: string; latencyMs: number | null; error: string | null; createdAt: Date }, messageId: number | null) {
    return {
      id: row.id,
      message_id: messageId,
      channel_id: row.channelId,
      channel_name: row.channelName,
      status: row.status,
      latency_ms: row.latencyMs,
      error: row.error,
      created_at: row.createdAt.toISOString(),
    };
  }
}
