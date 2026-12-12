import '@/lib/i18n';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderHook } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { settingsKeys } from '@/features/settings/api';
import { useComposeLauncher } from './useComposeLauncher';

it('launches a fresh compose page synchronously and focuses existing drafts without navigation', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(settingsKeys.detail, {});
  const popup = { focus: vi.fn(), location: { pathname: 'about:blank', assign: vi.fn() }, sessionStorage };
  const open = vi.spyOn(window, 'open').mockReturnValue(popup as unknown as Window);
  try {
    const { result } = renderHook(useComposeLauncher, {
      wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
    });
    await result.current.launch();
    expect(popup.location.assign).toHaveBeenCalledWith('/compose');
    popup.location.pathname = '/compose';
    await result.current.launch({ mode: 'new', draftId: 'saved' });
    expect(open).toHaveBeenLastCalledWith('', 'mailquay-compose:saved', expect.any(String));
    expect(popup.location.assign).toHaveBeenCalledTimes(1);
    expect(popup.focus).toHaveBeenCalledTimes(2);
  } finally {
    open.mockRestore();
  }
});
