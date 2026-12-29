import { Injectable, OnApplicationShutdown, OnModuleInit } from '@nestjs/common';
import { PrismaClient } from '@prisma/client';

@Injectable()
export class PrismaService
  extends PrismaClient
  implements OnModuleInit, OnApplicationShutdown
{
  async softDeleteAccount(id: number) {
    await this.$transaction([
      this.user.update({
        where: { id },
        data: {
          username: `deleted_${id}`, displayName: `已注销用户${id}`,
          email: null, passwordHash: null, accessToken: null,
          status: 'disabled', deletedAt: new Date(),
        },
      }),
      this.oAuthBinding.deleteMany({ where: { userId: id } }),
      this.channel.deleteMany({ where: { ownerId: id } }),
      this.webhook.deleteMany({ where: { ownerId: id } }),
    ]);
    return { deleted: id };
  }

  async onModuleInit(): Promise<void> {
    await this.$connect();
  }

  async onApplicationShutdown(): Promise<void> {
    await this.$disconnect();
  }
}
