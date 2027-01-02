import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, call } from '@/api/client';
import { useAuthStore } from '@/stores/auth';
import { ACCOUNT_REMOVAL_NOTICE } from '@/lib/account';
import { errMessage } from '@/lib/errors';
import { formatDate } from '@/lib/format';
import { useDebouncedValue, useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import { useConfirm } from '@/components/ui/Modal';
import type { PageMeta, User, UserPageData } from '@nectarpush/shared';
import { PageHead, Empty, SkeletonRows, Alert } from '@/components/ui/Feedback';
import { Switch } from '@/components/ui/Field';
import { UserRoleBadge, UserStatusBadge } from '@/components/ui/StatusBadge';
import { TableFoot } from '@/components/ui/Pagination';
import { Icon } from '@/components/ui/Icon';
import {
  canDeleteUser,
  canDisableUser,
  canEditUser,
  canRestoreUser,
  isSelf,
} from './userPermissions';

export function UsersPage() {
  useDocumentTitle('用户管理');
  const actor = useAuthStore((s) => s.user);
  const [keyword, setKeyword] = useState('');
  const debounced = useDebouncedValue(keyword, 350);
  const [page, setPage] = useState(1);
  const [includeDeleted, setIncludeDeleted] = useState(false);
  const [pending, setPending] = useState<{ id: number; action: string } | null>(null);
  const qc = useQueryClient();
  const confirm = useConfirm();

  const q = useQuery({
    queryKey: ['users', page, debounced, includeDeleted],
    queryFn: () =>
      call<UserPageData>(
        api.GET('/api/users', {
          params: { query: { page, page_size: 10, keyword: debounced || undefined, include_deleted: includeDeleted || undefined } },
        }),
      ),
  });

  const items: User[] = q.data?.items ?? [];
  const meta = q.data?.page as PageMeta | undefined;

  function refresh() {
    qc.invalidateQueries({ queryKey: ['users'] });
  }

  async function manage(u: User, action: 'enable' | 'disable') {
    if (pending) return;
    setPending({ id: u.id, action });
    try {
      if (action === 'disable') {
        const ok = await confirm({
          title: '停用用户',
          message: `停用「${u.username}」后该用户将无法登录，历史消息保留，账号不会被删除。`,
          confirmText: '停用',
          cancelText: '取消',
          danger: true,
        });
        if (!ok) return;
      }
      await call(api.POST('/api/users/{id}/manage', { params: { path: { id: u.id } }, body: { action } }));
      toast.success(action === 'enable' ? '用户已启用' : '用户已停用');
      refresh();
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      setPending(null);
    }
  }

  async function remove(u: User) {
    if (pending) return;
    setPending({ id: u.id, action: 'delete' });
    try {
      const ok = await confirm({
        title: '删除用户',
        message: `确定删除用户「${u.username}」吗？${ACCOUNT_REMOVAL_NOTICE}`,
        confirmText: '确认删除',
        cancelText: '取消',
        danger: true,
      });
      if (!ok) return;
      await call(api.DELETE('/api/users/{id}', { params: { path: { id: u.id } } }));
      toast.success('用户已删除');
      refresh();
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      setPending(null);
    }
  }

  async function restore(u: User) {
    if (pending) return;
    setPending({ id: u.id, action: 'restore' });
    try {
      await call(api.POST('/api/users/{id}/restore', { params: { path: { id: u.id } }, body: {} }));
      toast.success('用户已恢复，请重置密码。原通道、Webhook 和第三方绑定无法恢复。');
      refresh();
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      setPending(null);
    }
  }

  return (
    <>
      <PageHead
        eyebrow="Admin / Users"
        title="用户管理"
        description="管理账号、角色与访问状态"
        actions={
          <Link className="btn btn-primary" to="/users/new">
            <Icon name="plus" /> 添加用户
          </Link>
        }
      />

      <div className="panel">
        <div className="table-toolbar">
          <div className="toolbar-search">
            <Icon name="search" className="toolbar-search-icon" />
            <input
              className="input"
              placeholder="搜索用户名或显示名"
              value={keyword}
              onChange={(e) => {
                setKeyword(e.target.value);
                setPage(1);
              }}
              aria-label="搜索用户"
            />
          </div>
          <span className="spacer" />
          <span className="row-gap">
            <span className="small muted">显示已注销用户</span>
            <Switch checked={includeDeleted} onChange={(v) => { setIncludeDeleted(v); setPage(1); }} label="显示已注销用户" />
          </span>
        </div>
        {includeDeleted && (
          <p className="field-help" style={{ padding: '0 16px' }}>
            已注销账号仅保留「恢复」入口；原通道、Webhook 和第三方绑定无法恢复，恢复后需重置密码。
          </p>
        )}

        {q.isError ? (
          <Alert
            tone="error"
            actions={
              <button className="btn btn-sm" onClick={() => void q.refetch()}>
                重试
              </button>
            }
          >
            加载失败：{errMessage(q.error)}
          </Alert>
        ) : q.isLoading ? (
          <SkeletonRows rows={6} />
        ) : items.length === 0 ? (
          <Empty icon="users" title="没有匹配的用户" description="调整搜索条件，或新增一个用户。">
            <Link className="btn btn-primary" to="/users/new">
              <Icon name="plus" /> 添加用户
            </Link>
          </Empty>
        ) : (
          <>
            <div className="table-scroll">
              <table className="data-table responsive-table">
                <thead>
                  <tr>
                    <th>用户名</th>
                    <th>邮箱</th>
                    <th>角色</th>
                    <th>状态</th>
                    <th>创建时间</th>
                    <th style={{ textAlign: 'right' }}>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {items.map((u) => {
                    const target = { id: u.id, role: u.role };
                    const rowBusy = pending?.id === u.id;
                    const selfRow = !!actor && isSelf(actor, target);
                    const allowEdit = !!actor && canEditUser(actor, target);
                    const allowToggle = !!actor && canDisableUser(actor, target);
                    const allowDelete = !!actor && canDeleteUser(actor, target);
                    const allowRestore = !!actor && canRestoreUser(actor, target);
                    return (
                      <tr key={u.id}>
                        <td className="record-title" data-label="用户名">
                          <strong>{u.username}</strong>
                          {u.display_name && <div className="muted-text">{u.display_name}</div>}
                        </td>
                        <td className="muted-text" data-label="邮箱">{u.email ?? '—'}</td>
                        <td data-label="角色"><UserRoleBadge role={u.role} /></td>
                        <td className="record-status" data-label="状态"><UserStatusBadge status={u.status} deleted={!!u.deleted_at} /></td>
                        <td className="muted-text" data-label="创建时间">{formatDate(u.created_at)}</td>
                        <td className="record-actions" data-label="操作" style={{ textAlign: 'right' }}>
                          {u.deleted_at ? (
                            <div className="row-gap" style={{ justifyContent: 'flex-end' }}>
                              {allowRestore ? (
                                <button className="btn btn-sm btn-ghost" disabled={rowBusy} onClick={() => restore(u)}>恢复</button>
                              ) : (
                                <span className="small muted">无可用操作</span>
                              )}
                            </div>
                          ) : (
                            <div className="row-gap" style={{ justifyContent: 'flex-end' }}>
                              {allowEdit && <Link className="table-link" to={`/users/${u.id}/edit`}>编辑</Link>}
                              {allowToggle && (
                                <button
                                  className="btn btn-sm btn-ghost"
                                  disabled={rowBusy}
                                  onClick={() => manage(u, u.status === 'active' ? 'disable' : 'enable')}
                                >
                                  {u.status === 'active' ? '停用' : '启用'}
                                </button>
                              )}
                              {allowDelete && (
                                <button className="btn btn-sm btn-ghost text-danger" disabled={rowBusy} onClick={() => remove(u)}>删除</button>
                              )}
                              {!allowEdit && !allowToggle && !allowDelete && (
                                <span className="small muted">无可用操作</span>
                              )}
                              {selfRow && <span className="small muted">本人</span>}
                            </div>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            <TableFoot total={meta?.total ?? items.length} page={meta?.page ?? page} totalPages={meta?.total_pages ?? 1} onChange={setPage} unit="人" />
          </>
        )}
      </div>
    </>
  );
}
