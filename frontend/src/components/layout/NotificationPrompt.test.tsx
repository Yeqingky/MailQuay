import '@/lib/i18n';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { NotificationPrompt } from '@/components/layout/NotificationPrompt';
import { useToastStore } from '@/components/ui/toast';
import { useUiStore } from '@/stores/ui';

class MockNotification {
  static permission: NotificationPermission = 'default';
  static requestPermission = vi.fn(async () => 'granted' as NotificationPermission);
}

const warningText = /Browser notifications are disabled in this browser\./;

function resetPromptState() {
  useUiStore.setState({
    desktopNotifications: false,
    notificationSound: false,
    pushActive: false,
    notificationPromptRequested: false,
    notificationPromptIgnored: false,
  });
  useToastStore.setState({ toasts: [] });
}

beforeEach(() => {
  MockNotification.permission = 'default';
  MockNotification.requestPermission.mockReset();
  MockNotification.requestPermission.mockResolvedValue('granted');
  vi.stubGlobal('Notification', MockNotification as unknown as typeof Notification);
  resetPromptState();
});

afterEach(() => {
  vi.unstubAllGlobals();
  resetPromptState();
});

describe('NotificationPrompt', () => {
  it('stays hidden during a normal page visit', () => {
    render(<NotificationPrompt />);

    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
  });

  it('shows the warning after login when notifications are not enabled', () => {
    useUiStore.setState({ notificationPromptRequested: true });
    render(<NotificationPrompt />);

    expect(screen.getByRole('region', { name: 'Browser notification warning' })).toBeVisible();
    expect(screen.getByText(warningText)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Enable notifications' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Ignore' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Close' })).toBeInTheDocument();
  });

  it('stays hidden until the next login after it is closed', async () => {
    const user = userEvent.setup();
    useUiStore.setState({ notificationPromptRequested: true });
    render(<NotificationPrompt />);

    await user.click(screen.getByRole('button', { name: 'Close' }));

    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
    expect(useUiStore.getState().notificationPromptRequested).toBe(false);
    expect(useUiStore.getState().notificationPromptIgnored).toBe(false);
  });

  it('hides the warning immediately and reports success through a toast', async () => {
    const user = userEvent.setup();
    const permission = Promise.withResolvers<NotificationPermission>();
    MockNotification.requestPermission.mockReturnValueOnce(permission.promise);
    useUiStore.setState({ notificationPromptRequested: true });
    render(<NotificationPrompt />);

    await user.click(screen.getByRole('button', { name: 'Enable notifications' }));

    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
    expect(useUiStore.getState().notificationPromptRequested).toBe(false);

    permission.resolve('granted');
    await waitFor(() => {
      expect(useUiStore.getState().desktopNotifications).toBe(true);
      expect(useToastStore.getState().toasts).toEqual([
        expect.objectContaining({
          title: 'Browser notifications are enabled.',
          variant: 'success',
        }),
      ]);
    });
  });

  it('hides the warning immediately and reports failure through a toast', async () => {
    const user = userEvent.setup();
    MockNotification.requestPermission.mockResolvedValueOnce('denied');
    useUiStore.setState({ notificationPromptRequested: true });
    render(<NotificationPrompt />);

    await user.click(screen.getByRole('button', { name: 'Enable notifications' }));

    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
    expect(useUiStore.getState().notificationPromptRequested).toBe(false);

    await waitFor(() => {
      expect(useToastStore.getState().toasts).toEqual([
        expect.objectContaining({
          title: 'Notification permission was not granted.',
          variant: 'destructive',
        }),
      ]);
    });
  });

  it('stays hidden permanently after it is ignored', async () => {
    const user = userEvent.setup();
    useUiStore.setState({ notificationPromptRequested: true });
    const { unmount } = render(<NotificationPrompt />);

    await user.click(screen.getByRole('button', { name: 'Ignore' }));

    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
    expect(useUiStore.getState().notificationPromptIgnored).toBe(true);
    expect(useUiStore.getState().notificationPromptRequested).toBe(false);
    expect(window.localStorage.getItem('mailquay:ui')).toContain(
      '"notificationPromptIgnored":true',
    );

    unmount();
    useUiStore.getState().requestNotificationPrompt();
    render(<NotificationPrompt />);
    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
  });

  it('does not prompt when notifications are already granted', () => {
    MockNotification.permission = 'granted';
    useUiStore.setState({ notificationPromptRequested: true });
    render(<NotificationPrompt />);

    expect(screen.queryByText(warningText)).not.toBeInTheDocument();
  });

  it('shows the warning without enable actions when permission is denied', () => {
    MockNotification.permission = 'denied';
    useUiStore.setState({ notificationPromptRequested: true });
    render(<NotificationPrompt />);

    expect(screen.getByText(warningText)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Enable notifications' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Ignore' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Close' })).toBeInTheDocument();
  });
});
