import type { UserRole } from '@nectarpush/shared';
import { ROLE_RANK } from '@/lib/format';

/**
 * 用户管理入口的权限判断，逐条对应 Go 实现：
 * - manage（启停/升降级/授权）：`rank(target) >= rank(actor) && target != actor → 403`
 * - 查看 / 编辑 / 删除 / OAuth 绑定 / 恢复：`assertLowerRole` 只允许严格低于自身的角色
 * - 停用 root：`不能禁用 root 用户`
 * - 提升：目标必须是普通用户，且只有 root 可以执行（`rank('admin') >= rank(actor) → 403`）
 * - 降级：目标必须是管理员；root 可降级他人，管理员只能降级本人
 * - 创建：只能分配严格低于自身角色的用户
 */

export type RoleActor = { id: number; role: UserRole };
export type RoleTarget = { id: number; role: UserRole };

export function isSelf(actor: RoleActor, target: RoleTarget): boolean {
  return actor.id === target.id;
}

export function canManageUser(actor: RoleActor, target: RoleTarget): boolean {
  return isSelf(actor, target) || ROLE_RANK[target.role] < ROLE_RANK[actor.role];
}

export function canEditUser(actor: RoleActor, target: RoleTarget): boolean {
  return ROLE_RANK[target.role] < ROLE_RANK[actor.role];
}

export function canDisableUser(actor: RoleActor, target: RoleTarget): boolean {
  return target.role !== 'root' && canManageUser(actor, target);
}

export function canDeleteUser(actor: RoleActor, target: RoleTarget): boolean {
  return target.role !== 'root' && canEditUser(actor, target);
}

export function canRestoreUser(actor: RoleActor, target: RoleTarget): boolean {
  return canEditUser(actor, target);
}

export function canPromoteUser(actor: RoleActor, target: RoleTarget): boolean {
  return target.role === 'user' && ROLE_RANK['admin'] < ROLE_RANK[actor.role];
}

export function canDemoteUser(actor: RoleActor, target: RoleTarget): boolean {
  return target.role === 'admin' && (isSelf(actor, target) || ROLE_RANK['admin'] < ROLE_RANK[actor.role]);
}

/** 创建时可分配的角色：严格低于操作者，root 也不能创建 root。 */
export function assignableRoles(actorRole: UserRole): UserRole[] {
  const actorRank = ROLE_RANK[actorRole];
  return (['user', 'admin', 'root'] as UserRole[]).filter((role) => ROLE_RANK[role] < actorRank);
}
