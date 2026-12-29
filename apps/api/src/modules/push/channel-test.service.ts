import { Injectable } from '@nestjs/common';
import type { Channel } from '@prisma/client';
import { getAdapter } from '../../channels/registry';
import { PrismaService } from '../../prisma/prisma.service';
import { ChannelsService } from '../channels/channels.service';

@Injectable()
export class ChannelTestService {
  constructor(
    private readonly prisma: PrismaService,
    private readonly channels: ChannelsService,
  ) {}

  /**
   * Channel test send. Group channels fan out to their children — the adapter
   * itself never sends (the send pipeline owns fan-out), so testing a group
   * used to always fail with a developer-facing message.
   */
  async testChannel(
    channel: Channel,
    overrideTo?: string,
  ): Promise<{ success: boolean; message: string; latency_ms: number | null; raw: string | null }> {
    if (channel.type === 'group') return this.testGroupChannel(channel, overrideTo);

    const adapter = getAdapter(channel.type);
    if (!adapter) return { success: false, message: `不支持的通道类型：${channel.type}`, latency_ms: null, raw: null };
    const owner = await this.prisma.user.findUnique({ where: { id: channel.ownerId } });
    const cfg = this.channels.decryptConfig(channel.config);
    const result = await adapter.send(cfg, {
      title: 'NectarPush 测试消息',
      description: '这是一条测试消息，如果你看到了说明通道配置正确',
      renderMode: 'markdown',
    }, {
      userId: channel.ownerId,
      username: owner?.username ?? '',
      allowSendEmailToOthers: owner?.allowSendEmailToOthers ?? false,
      channelName: channel.name,
      overrideTo,
    });
    return {
      success: result.success,
      message: result.message ?? '',
      latency_ms: result.latencyMs ?? null,
      raw: result.raw ?? null,
    };
  }

  /**
   * Group test send: fan out to the configured children and aggregate like a
   * real delivery, but report every child's own result so the user can see
   * exactly which member of the group is broken.
   */
  private async testGroupChannel(
    channel: Channel,
    overrideTo?: string,
  ): Promise<{ success: boolean; message: string; latency_ms: number | null; raw: string | null }> {
    const childIds = this.channels.groupChildIds(channel);
    if (childIds.length === 0) {
      return { success: false, message: '群组未配置子通道', latency_ms: null, raw: null };
    }
    const children = await this.prisma.channel.findMany({
      where: { id: { in: childIds }, ownerId: channel.ownerId },
      orderBy: { id: 'asc' },
    });
    const owner = await this.prisma.user.findUnique({ where: { id: channel.ownerId } });
    const started = Date.now();

    const lines: string[] = [];
    let okCount = 0;
    for (const child of children) {
      if (!child.enabled) {
        lines.push(`${child.name}（${child.type}）：已禁用，已跳过`);
        continue;
      }
      const adapter = getAdapter(child.type);
      if (!adapter) {
        lines.push(`${child.name}（${child.type}）：不支持的通道类型`);
        continue;
      }
      const res = await adapter.send(
        this.channels.decryptConfig(child.config),
        {
          title: 'NectarPush 测试消息',
          description: '这是一条测试消息，如果你看到了说明通道配置正确',
          renderMode: 'markdown',
        },
        {
          userId: channel.ownerId,
          username: owner?.username ?? '',
          allowSendEmailToOthers: owner?.allowSendEmailToOthers ?? false,
          channelName: child.name,
          overrideTo,
        },
      );
      if (res.success) okCount += 1;
      lines.push(`${child.name}（${child.type}）：${res.success ? '成功' : `失败 - ${res.message ?? '未知错误'}`}`);
    }

    const missing = childIds.filter((id) => !children.some((c) => c.id === id));
    if (missing.length > 0) lines.push(`已失效的子通道 id：${missing.join(',')}`);

    return {
      success: okCount > 0 && okCount === children.filter((c) => c.enabled).length,
      message: lines.join('\n'),
      latency_ms: Date.now() - started,
      raw: null,
    };
  }
}
