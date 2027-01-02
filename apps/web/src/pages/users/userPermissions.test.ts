import { describe, expect, it } from 'vitest';
import type { UserRole } from '@nectarpush/shared';
import {
  assignableRoles,
  canDeleteUser,
  canDemoteUser,
  canDisableUser,
  canEditUser,
  canManageUser,
  canPromoteUser,
  canRestoreUser,
  isSelf,
} from './userPermissions';

const actor = (id: number, role: UserRole) => ({ id, role });
const target = (id: number, role: UserRole) => ({ id, role });

describe('canManageUser', () => {
  it('lets root manage admins and users, but not other root', () => {
    expect(canManageUser(actor(1, 'root'), target(2, 'admin'))).toBe(true);
    expect(canManageUser(actor(1, 'root'), target(3, 'user'))).toBe(true);
    expect(canManageUser(actor(1, 'root'), target(9, 'root'))).toBe(false);
  });

  it('lets admin manage users but not another admin', () => {
    expect(canManageUser(actor(2, 'admin'), target(3, 'user'))).toBe(true);
    expect(canManageUser(actor(2, 'admin'), target(4, 'admin'))).toBe(false);
    expect(canManageUser(actor(2, 'admin'), target(1, 'root'))).toBe(false);
  });

  it('allows self-service because the server exempts the actor id', () => {
    expect(isSelf(actor(2, 'admin'), target(2, 'admin'))).toBe(true);
    expect(canManageUser(actor(2, 'admin'), target(2, 'admin'))).toBe(true);
  });
});

describe('canDisableUser', () => {
  it('never allows disabling a root target, including self', () => {
    expect(canDisableUser(actor(1, 'root'), target(1, 'root'))).toBe(false);
    expect(canDisableUser(actor(2, 'admin'), target(1, 'root'))).toBe(false);
  });

  it('allows disabling lower roles', () => {
    expect(canDisableUser(actor(1, 'root'), target(2, 'admin'))).toBe(true);
    expect(canDisableUser(actor(2, 'admin'), target(3, 'user'))).toBe(true);
  });
});

describe('edit / delete / restore', () => {
  it('only allows strictly lower roles', () => {
    expect(canEditUser(actor(1, 'root'), target(2, 'admin'))).toBe(true);
    expect(canEditUser(actor(2, 'admin'), target(3, 'user'))).toBe(true);
    expect(canEditUser(actor(2, 'admin'), target(2, 'admin'))).toBe(false);
    expect(canEditUser(actor(2, 'admin'), target(1, 'root'))).toBe(false);
  });

  it('never allows deleting root', () => {
    expect(canDeleteUser(actor(1, 'root'), target(1, 'root'))).toBe(false);
    expect(canDeleteUser(actor(1, 'root'), target(2, 'admin'))).toBe(true);
    expect(canDeleteUser(actor(2, 'admin'), target(3, 'user'))).toBe(true);
  });

  it('restore follows the same strictly-lower rule', () => {
    expect(canRestoreUser(actor(1, 'root'), target(5, 'admin'))).toBe(true);
    expect(canRestoreUser(actor(2, 'admin'), target(5, 'admin'))).toBe(false);
  });
});

describe('role changes', () => {
  it('only root can promote a plain user', () => {
    expect(canPromoteUser(actor(1, 'root'), target(3, 'user'))).toBe(true);
    expect(canPromoteUser(actor(2, 'admin'), target(3, 'user'))).toBe(false);
    expect(canPromoteUser(actor(1, 'root'), target(2, 'admin'))).toBe(false);
  });

  it('demote requires an admin target and allows admin self-demotion', () => {
    expect(canDemoteUser(actor(1, 'root'), target(2, 'admin'))).toBe(true);
    expect(canDemoteUser(actor(2, 'admin'), target(2, 'admin'))).toBe(true);
    expect(canDemoteUser(actor(2, 'admin'), target(4, 'admin'))).toBe(false);
    expect(canDemoteUser(actor(1, 'root'), target(3, 'user'))).toBe(false);
  });
});

describe('assignableRoles', () => {
  it('root can create user and admin, never root', () => {
    expect(assignableRoles('root')).toEqual(['user', 'admin']);
  });

  it('admin can only create plain users', () => {
    expect(assignableRoles('admin')).toEqual(['user']);
  });

  it('user cannot create anyone', () => {
    expect(assignableRoles('user')).toEqual([]);
  });
});
