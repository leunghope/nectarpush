import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { useUIStore } from '@/stores/ui';
import { ToastStack } from './Toast';

describe('ToastStack', () => {
  beforeEach(() => {
    useUIStore.setState({ toasts: [] });
  });

  it('does not expose empty status or alert roles when there are no toasts', () => {
    render(<ToastStack />);

    expect(screen.queryByRole('status')).not.toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('routes error toasts to role="alert" and other kinds to role="status"', () => {
    useUIStore.setState({
      toasts: [
        { id: 1, kind: 'success', message: '保存成功' },
        { id: 2, kind: 'info', message: '已提交异步发送' },
        { id: 3, kind: 'warning', message: '未保存记录' },
        { id: 4, kind: 'error', message: '请求失败' },
      ],
    });
    render(<ToastStack />);

    const statusRegion = screen.getByRole('status');
    const alertRegion = screen.getByRole('alert');

    expect(statusRegion).toHaveAttribute('aria-live', 'polite');
    expect(alertRegion).toHaveAttribute('aria-live', 'assertive');

    expect(within(statusRegion).getByText('保存成功')).toBeInTheDocument();
    expect(within(statusRegion).getByText('已提交异步发送')).toBeInTheDocument();
    expect(within(statusRegion).getByText('未保存记录')).toBeInTheDocument();
    expect(within(statusRegion).queryByText('请求失败')).not.toBeInTheDocument();

    expect(within(alertRegion).getByText('请求失败')).toBeInTheDocument();
    expect(within(alertRegion).queryByText('保存成功')).not.toBeInTheDocument();
  });

  it('removes the clicked toast when the close button is activated', () => {
    useUIStore.setState({
      toasts: [
        { id: 10, kind: 'success', message: '第一条' },
        { id: 11, kind: 'error', message: '第二条' },
      ],
    });
    render(<ToastStack />);

    const buttons = screen.getAllByRole('button', { name: '关闭提示' });
    expect(buttons).toHaveLength(2);

    fireEvent.click(buttons[1]);
    expect(screen.queryByText('第二条')).not.toBeInTheDocument();
    expect(screen.getByText('第一条')).toBeInTheDocument();
  });
});
