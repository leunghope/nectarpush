import { useEffect, useRef, useState, type FormEvent } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError, api, call } from '@/api/client';
import { useAuthStore } from '@/stores/auth';
import { ACCOUNT_REMOVAL_NOTICE } from '@/lib/account';
import { errMessage } from '@/lib/errors';
import { USER_ROLE_LABEL, formatDate } from '@/lib/format';
import { useDocumentTitle } from '@/hooks/misc';
import { toast } from '@/stores/ui';
import type { User, UserOAuthListData, UserRole } from '@nectarpush/shared';
import { PageHead, Alert, SkeletonRows } from '@/components/ui/Feedback';
import { Field, Switch } from '@/components/ui/Field';
import { useConfirm, type ConfirmOptions } from '@/components/ui/Modal';
import { UserRoleBadge, UserStatusBadge } from '@/components/ui/StatusBadge';
import {
  assignableRoles,
  canDeleteUser,
  canDemoteUser,
  canDisableUser,
  canManageUser,
  canPromoteUser,
} from './userPermissions';

type ManageAction =
  | 'enable'
  | 'disable'
  | 'promote'
  | 'demote'
  | 'allow_send_email_to_others'
  | 'disallow_send_email_to_others'
  | 'allow_save_message'
  | 'disallow_save_message';

export function UserEditPage() {
  const { id } = useParams<{ id: string }>();
  // 切换路由时重建表单，草稿和密码只属于本次用户访问。
  return <UserEditForm key={id ?? 'new'} />;
}

function UserEditForm() {
  const { id } = useParams<{ id: string }>();
  const isEdit = !!id;
  useDocumentTitle(isEdit ? '编辑用户' : '新增用户');
  const navigate = useNavigate();
  const qc = useQueryClient();
  const confirm = useConfirm();
  const actor = useAuthStore((s) => s.user);

  const userQ = useQuery({
    queryKey: ['user', id],
    queryFn: () => call<User>(api.GET('/api/users/{id}', { params: { path: { id: Number(id) } } })),
    enabled: isEdit,
  });

  const [form, setForm] = useState({
    username: '',
    displayName: '',
    password: '',
    baseline: null as { username: string; displayName: string } | null,
  });
  const { username, displayName, password, baseline } = form;
  const [createRole, setCreateRole] = useState<UserRole>('user');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [pendingAction, setPendingAction] = useState<string | null>(null);
  const submittingRef = useRef(false);
  const passwordRevisionRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  // 只同步未被改动过的字段：角色/状态操作触发的刷新不能覆盖尚未保存的资料输入。
  useEffect(() => {
    const u = userQ.data;
    if (!u) return;
    const server = { username: u.username, displayName: u.display_name ?? '' };
    setForm((cur) => ({
      ...cur,
      username: cur.baseline === null || cur.username === cur.baseline.username ? server.username : cur.username,
      displayName: cur.baseline === null || cur.displayName === cur.baseline.displayName ? server.displayName : cur.displayName,
      baseline: server,
    }));
  }, [userQ.data]);

  const dirty = !!password || (baseline !== null && (
    username !== baseline.username || displayName !== baseline.displayName
  ));

  const current = userQ.data;
  const actionBusy = pendingAction !== null;

  const createRoleOptions = actor ? assignableRoles(actor.role) : [];
  const effectiveCreateRole: UserRole = createRoleOptions.includes(createRole)
    ? createRole
    : (createRoleOptions[0] ?? 'user');

  const oauthQ = useQuery({
    queryKey: ['user-oauth', id],
    queryFn: () => call<UserOAuthListData>(api.GET('/api/users/{id}/oauth', { params: { path: { id: Number(id) } } })),
    enabled: isEdit && !!current,
  });

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (submittingRef.current || busy || actionBusy || (isEdit && !baseline)) return;
    setError('');
    if (!username.trim()) return setError('请填写用户名');
    if (!isEdit && !password) return setError('请填写初始密码');
    if (!isEdit && createRoleOptions.length === 0) return setError('当前账户不能创建用户');
    if (password && (password.length < 8 || password.length > 20)) return setError('密码长度需为 8–20 位');
    const targetId = id;
    const submitted = { username, displayName, password };
    const passwordRevision = passwordRevisionRef.current;
    const body = {
      username: submitted.username.trim(),
      display_name: submitted.displayName.trim(),
      password: submitted.password || undefined,
    };
    submittingRef.current = true;
    setBusy(true);
    try {
      if (isEdit) {
        const saved = await call<User>(api.PATCH('/api/users/{id}', {
          params: { path: { id: Number(targetId) } },
          body,
        }));
        qc.invalidateQueries({ queryKey: ['user', targetId] });
        qc.invalidateQueries({ queryKey: ['users'] });
        if (!mountedRef.current) return;
        setForm((cur) => ({
          ...cur,
          username: cur.username === submitted.username ? saved.username : cur.username,
          displayName: cur.displayName === submitted.displayName ? (saved.display_name ?? '') : cur.displayName,
          password: passwordRevisionRef.current === passwordRevision ? '' : cur.password,
          baseline: { username: saved.username, displayName: saved.display_name ?? '' },
        }));
        toast.success('用户已保存');
      } else {
        await call(api.POST('/api/users', {
          body: { ...body, password: submitted.password, display_name: body.display_name || undefined, role: effectiveCreateRole },
        }));
        qc.invalidateQueries({ queryKey: ['users'] });
        if (!mountedRef.current) return;
        toast.success('用户已创建');
        navigate('/users', { replace: true });
      }
    } catch (err) {
      if (mountedRef.current) setError(errMessage(err));
    } finally {
      submittingRef.current = false;
      if (mountedRef.current) setBusy(false);
    }
  }

  async function manage(action: ManageAction, successText: string, confirmOptions?: ConfirmOptions): Promise<boolean> {
    if (actionBusy) return false;
    setPendingAction(action);
    try {
      if (confirmOptions) {
        const ok = await confirm(confirmOptions);
        if (!ok) return false;
      }
      await call(api.POST('/api/users/{id}/manage', { params: { path: { id: Number(id) } }, body: { action } }));
      toast.success(successText);
      qc.invalidateQueries({ queryKey: ['user', id] });
      qc.invalidateQueries({ queryKey: ['users'] });
      return true;
    } catch (err) {
      toast.error(errMessage(err));
      return false;
    } finally {
      setPendingAction(null);
    }
  }

  async function changeRole(next: UserRole) {
    if (!current || !actor || next === current.role || actionBusy) return;
    if (next === 'admin' && current.role === 'user') {
      if (!canPromoteUser(actor, current)) {
        toast.error('无权提升该用户');
        return;
      }
      await manage('promote', '已提升为管理员');
      return;
    }
    if (next === 'user' && current.role === 'admin') {
      if (!canDemoteUser(actor, current)) {
        toast.error('无权降级该用户');
        return;
      }
      await manage('demote', '已降级为普通用户', {
        title: '降级用户',
        message: `将「${current.username}」从管理员降级为普通用户后，其管理入口立即失效；账号、消息与通道保持不变。`,
        confirmText: '降级',
        danger: true,
      });
    }
  }

  function toggleStatus(next: boolean) {
    if (!current || !actor || actionBusy) return;
    if (next) {
      void manage('enable', '已启用');
      return;
    }
    if (!canDisableUser(actor, current)) return;
    void manage('disable', '已停用', {
      title: '停用用户',
      message: `停用「${current.username}」后该用户将无法登录，历史消息保留，账号不会被删除。`,
      confirmText: '停用',
      danger: true,
    });
  }

  function togglePermission(kind: 'email' | 'save', next: boolean) {
    if (actionBusy) return;
    if (kind === 'email') {
      void manage(
        next ? 'allow_send_email_to_others' : 'disallow_send_email_to_others',
        next ? '已开启：可发送给他人邮箱' : '已关闭：仅可发送给本人邮箱',
      );
    } else {
      void manage(
        next ? 'allow_save_message' : 'disallow_save_message',
        next ? '已开启：保存消息' : '已关闭：不保存消息',
      );
    }
  }

  async function removeUser() {
    if (!current || !actor || actionBusy) return;
    if (!canDeleteUser(actor, current)) return;
    setPendingAction('delete');
    try {
      const ok = await confirm({
        title: '删除用户',
        message: `确定删除用户「${current.username}」吗？${ACCOUNT_REMOVAL_NOTICE}`,
        confirmText: '确认删除',
        danger: true,
      });
      if (!ok) return;
      await call(api.DELETE('/api/users/{id}', { params: { path: { id: Number(id) } } }));
      toast.success('用户已删除');
      qc.invalidateQueries({ queryKey: ['users'] });
      navigate('/users', { replace: true });
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      setPendingAction(null);
    }
  }

  async function unbindOAuth(provider: string, label: string) {
    if (actionBusy) return;
    setPendingAction(`oauth:${provider}`);
    try {
      const ok = await confirm({
        title: '解绑第三方登录',
        message: `解绑「${label}」后，用户「${current?.username ?? ''}」将不能再用它登录，需要重新绑定。若该用户尚未设置登录密码，服务端会拒绝解绑，请先重置密码。`,
        confirmText: '确认解绑',
        danger: true,
      });
      if (!ok) return;
      await call(api.DELETE('/api/users/{id}/oauth/{provider}', {
        params: { path: { id: Number(id), provider } },
      }));
      toast.success('已解绑');
      qc.invalidateQueries({ queryKey: ['user-oauth', id] });
    } catch (err) {
      toast.error(errMessage(err));
    } finally {
      setPendingAction(null);
    }
  }

  if (isEdit && userQ.isLoading) {
    return (
      <>
        <PageHead eyebrow="Admin / Users" title="编辑用户" />
        <div className="panel"><div className="panel-body"><SkeletonRows rows={6} /></div></div>
      </>
    );
  }
  if (isEdit && userQ.isError) {
    const forbidden = userQ.error instanceof ApiError && userQ.error.code === 'FORBIDDEN';
    return (
      <>
        <PageHead eyebrow="Admin / Users" title="编辑用户" />
        <Alert tone="error">
          {forbidden
            ? '不能查看或编辑权限不低于自己的用户（含本人）。请从用户列表选择权限更低的账号。'
            : `加载失败：${errMessage(userQ.error)}`}
        </Alert>
        <div style={{ marginTop: 16 }}><Link className="btn" to="/users">返回用户列表</Link></div>
      </>
    );
  }

  const allowManage = !!actor && !!current && canManageUser(actor, current);
  const allowDisable = !!actor && !!current && canDisableUser(actor, current);
  const allowPromote = !!actor && !!current && canPromoteUser(actor, current);
  const allowDemote = !!actor && !!current && canDemoteUser(actor, current);
  const allowDelete = !!actor && !!current && canDeleteUser(actor, current);
  const roleEditable = !!current && current.role !== 'root' && (allowPromote || allowDemote);
  const roleOptions: UserRole[] = !current
    ? []
    : current.role === 'user'
      ? allowPromote
        ? ['user', 'admin']
        : ['user']
      : current.role === 'admin'
        ? allowDemote
          ? ['user', 'admin']
          : ['admin']
        : ['root'];

  const invalidUsername = error === '请填写用户名' && !username.trim();
  const invalidPassword = (error === '请填写初始密码' && !password) || (error === '密码长度需为 8–20 位' && !!password && (password.length < 8 || password.length > 20));

  return (
    <>
      <PageHead
        eyebrow="Admin / Users"
        title={isEdit ? '编辑用户' : '新增用户'}
        description={isEdit ? `uid_${id}` : '创建新的账户并分配初始角色'}
        actions={
          <>
            <Link className="btn btn-ghost" to="/users">返回用户列表</Link>
            <button className="btn btn-primary" type="submit" form="user-form" disabled={busy || actionBusy}>
              {busy ? '保存中…' : '保存用户'}
            </button>
          </>
        }
      />

      <div className={isEdit ? 'stack' : ''}>
        <section className="panel">
          <div className="panel-title">
            <div className="panel-title-copy">
              <h2>账号信息</h2>
              <p>{isEdit ? '登录凭据与展示名；修改后需点击「保存用户」才生效' : '登录凭据与展示名'}</p>
            </div>
          </div>
          <div className="panel-body">
            {error && <div id="user-form-error"><Alert tone="error">{error}</Alert></div>}
            {dirty && <p className="saved-note" role="status">未保存更改</p>}
            <form id="user-form" onSubmit={submit}>
              <Field label="用户名" htmlFor="u-username" hint="USERNAME" required>
                <input id="u-username" className="input" aria-required="true" aria-invalid={invalidUsername || undefined} aria-describedby={invalidUsername ? 'user-form-error' : undefined} value={username} onChange={(e) => setForm((cur) => ({ ...cur, username: e.target.value }))} />
              </Field>
              {isEdit && (
                <Field label="邮箱" htmlFor="u-email" hint="EMAIL">
                  <input id="u-email" className="input" value={current?.email ?? '—'} readOnly />
                </Field>
              )}
              <Field label="显示名" htmlFor="u-display" hint="DISPLAY NAME">
                <input id="u-display" className="input" value={displayName} onChange={(e) => setForm((cur) => ({ ...cur, displayName: e.target.value }))} />
              </Field>
              <Field
                label={isEdit ? '重置密码' : '初始密码'}
                htmlFor="u-password"
                hint={isEdit ? '留空则不修改 · 8–20 位' : '8–20 位'}
                required={!isEdit}
              >
                <input
                  id="u-password"
                  aria-required={!isEdit || undefined}
                  aria-invalid={invalidPassword || undefined}
                  aria-describedby={invalidPassword ? 'user-form-error' : undefined}
                  type="password"
                  className="input"
                  autoComplete="new-password"
                  value={password}
                  onChange={(e) => {
                    passwordRevisionRef.current += 1;
                    setForm((cur) => ({ ...cur, password: e.target.value }));
                  }}
                  placeholder={isEdit ? '留空保持不变' : ''}
                />
              </Field>
              {!isEdit && (
                <Field
                  label="初始角色"
                  htmlFor="u-role"
                  hint="ROLE"
                  error={createRoleOptions.length === 0 ? '当前账户不能创建用户' : undefined}
                >
                  <select
                    id="u-role"
                    className="select"
                    value={effectiveCreateRole}
                    onChange={(e) => setCreateRole(e.target.value as UserRole)}
                    disabled={createRoleOptions.length <= 1}
                  >
                    {createRoleOptions.map((r) => (
                      <option key={r} value={r}>{USER_ROLE_LABEL[r]}</option>
                    ))}
                  </select>
                  <p className="small muted" style={{ marginTop: 6 }}>
                    只能创建低于自身角色的用户（root 也不能创建 root）。
                  </p>
                </Field>
              )}
              {!isEdit && (
                <div className="section-actions">
                  <button className="btn btn-primary" type="submit" disabled={busy}>
                    {busy ? '保存中…' : '创建用户'}
                  </button>
                </div>
              )}
            </form>
          </div>
        </section>

        {isEdit && current && (
          <>
            <section className="panel">
              <div className="panel-title">
                <div className="panel-title-copy">
                  <h2>权限与状态</h2>
                  <p>角色、账号状态与投递授权在操作后立即生效，无需点击「保存用户」</p>
                </div>
              </div>
              <div className="panel-body">
                <div className="kv">
                  <div className="kv-row"><dt>用户 ID</dt><dd className="mono">{current.id}</dd></div>
                  <div className="kv-row"><dt>当前角色</dt><dd><UserRoleBadge role={current.role} /></dd></div>
                  <div className="kv-row"><dt>状态</dt><dd><UserStatusBadge status={current.status} /></dd></div>
                  <div className="kv-row"><dt>创建时间</dt><dd>{formatDate(current.created_at)}</dd></div>
                </div>

                <div className="setting-row">
                  <div className="setting-label">
                    <h3>角色</h3>
                    <p>
                      {current.role === 'root'
                        ? '超级管理员受保护，不能降级'
                        : roleEditable
                          ? '提升或降级立即生效'
                          : '当前账户无权修改该用户的角色'}
                    </p>
                  </div>
                  <div className="setting-control">
                    <select
                      className="select"
                      aria-label="角色"
                      value={current.role}
                      onChange={(e) => void changeRole(e.target.value as UserRole)}
                      disabled={!roleEditable || actionBusy}
                    >
                      {roleOptions.map((r) => (
                        <option key={r} value={r}>{USER_ROLE_LABEL[r]}</option>
                      ))}
                    </select>
                  </div>
                </div>

                <div className="setting-row">
                  <div className="setting-label">
                    <h3>账号状态</h3>
                    <p>
                      {current.role === 'root'
                        ? 'root 账号受保护，不能停用'
                        : '停用后无法登录，但历史消息保留'}
                    </p>
                  </div>
                  <div className="setting-control">
                    <Switch
                      checked={current.status === 'active'}
                      disabled={!allowDisable || actionBusy}
                      onChange={toggleStatus}
                      label={current.status === 'active' ? '已启用' : '已停用'}
                    />
                  </div>
                </div>

                {allowDelete && (
                  <div className="section-actions">
                    <button className="btn btn-sm btn-danger" onClick={removeUser} disabled={actionBusy}>删除用户</button>
                  </div>
                )}
              </div>
            </section>

            <section className="panel">
              <div className="panel-title">
                <div className="panel-title-copy">
                  <h2>权限</h2>
                  <p>消息发送与存储的细粒度控制；开关修改后立即生效</p>
                </div>
              </div>
              <div className="panel-body">
                <div className="setting-row">
                  <div className="setting-label">
                    <h3>向他人的邮箱发送消息</h3>
                    <p>允许该用户使用 email 通道发送给非本人邮箱</p>
                  </div>
                  <div className="setting-control">
                    <Switch
                      checked={current.permissions.send_email_to_others}
                      disabled={!allowManage || actionBusy}
                      onChange={(v) => togglePermission('email', v)}
                      label={current.permissions.send_email_to_others ? '已开启' : '已关闭'}
                    />
                  </div>
                </div>
                <div className="setting-row">
                  <div className="setting-label">
                    <h3>保存消息正文</h3>
                    <p>关闭后该用户的消息不落库，仅进行投递；异步投递也依赖此权限</p>
                  </div>
                  <div className="setting-control">
                    <Switch
                      checked={current.permissions.save_message}
                      disabled={!allowManage || actionBusy}
                      onChange={(v) => togglePermission('save', v)}
                      label={current.permissions.save_message ? '已开启' : '已关闭'}
                    />
                  </div>
                </div>
              </div>
            </section>

            <section className="panel">
              <div className="panel-title">
                <div className="panel-title-copy">
                  <h2>第三方登录</h2>
                  <p>该用户已绑定的 OAuth2 账户</p>
                </div>
              </div>
              <div className="panel-body">
                {oauthQ.isLoading ? (
                  <SkeletonRows rows={2} />
                ) : oauthQ.isError ? (
                  <Alert tone="error">加载失败：{errMessage(oauthQ.error)}</Alert>
                ) : (oauthQ.data?.items.length ?? 0) === 0 ? (
                  <p className="small muted">该用户尚未绑定第三方登录。</p>
                ) : (
                  <div className="kv">
                    {oauthQ.data?.items.map((b) => (
                      <div className="kv-row" key={b.provider}>
                        <dt>{b.display_name || b.provider}</dt>
                        <dd className="row-inline">
                          <span className="mono small">{b.oauth_id}</span>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            disabled={actionBusy}
                            onClick={() => unbindOAuth(b.provider, b.display_name || b.provider)}
                          >
                            解绑
                          </button>
                        </dd>
                      </div>
                    ))}
                  </div>
                )}
                <p className="small muted" style={{ marginTop: 10 }}>
                  绑定由用户本人在「个人设置 → 第三方登录」页面完成；管理员只能查看与解绑。解绑前请确认该用户已设置登录密码。
                </p>
              </div>
            </section>
          </>
        )}
      </div>
    </>
  );
}
