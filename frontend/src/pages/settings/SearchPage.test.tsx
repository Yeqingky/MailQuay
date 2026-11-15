import i18n from '@/lib/i18n';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fetchSearchIndex, reindexSearch } from '@/features/search/api';
import { fetchSettings, type Settings } from '@/features/settings/api';
import type * as SearchApi from '@/features/search/api';
import type * as SettingsApi from '@/features/settings/api';
import { SearchSettingsPage } from './SearchPage';

vi.mock('@/features/search/api', async (importOriginal) => {
  const actual = await importOriginal<typeof SearchApi>();
  return { ...actual, fetchSearchIndex: vi.fn(), reindexSearch: vi.fn() };
});

vi.mock('@/features/settings/api', async (importOriginal) => {
  const actual = await importOriginal<typeof SettingsApi>();
  return { ...actual, fetchSettings: vi.fn(), updateSettings: vi.fn() };
});

function makeSettings(): Settings {
  return {
    autoLocalConcurrency: true,
    searchConcurrency: 2,
    indexBatchSize: 50,
    concurrency: {
      syncConcurrency: 2,
      fetchConcurrency: 2,
      searchConcurrency: 2,
      indexBatchSize: 50,
    },
  } as unknown as Settings;
}

function renderPage() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  return render(
    <QueryClientProvider client={client}>
      <SearchSettingsPage />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.mocked(fetchSettings).mockReset().mockResolvedValue(makeSettings());
  vi.mocked(fetchSearchIndex).mockReset().mockResolvedValue({
    driver: 'bleve',
    mappingVersion: 1,
    documentCount: 42,
    available: true,
  });
  vi.mocked(reindexSearch).mockReset().mockResolvedValue({
    taskId: '018f0000-0000-7000-8000-000000000001',
  });
});

describe('SearchSettingsPage', () => {
  it('starts a rebuild from the index status section', async () => {
    const user = userEvent.setup();
    renderPage();

    const button = await screen.findByRole('button', {
      name: i18n.t('settings.searchIndex.rebuild'),
    });
    expect(button).toBeEnabled();

    await user.click(button);

    await waitFor(() => {
      expect(vi.mocked(reindexSearch)).toHaveBeenCalledTimes(1);
    });
  });

  it('disables the rebuild action when the index is unavailable', async () => {
    vi.mocked(fetchSearchIndex).mockResolvedValue({
      driver: 'bleve',
      mappingVersion: 1,
      documentCount: 0,
      available: false,
    });
    renderPage();

    expect(
      await screen.findByRole('button', { name: i18n.t('settings.searchIndex.rebuild') }),
    ).toBeDisabled();
  });
});
