import '@/lib/i18n';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Schemas } from '@/lib/api/client';
import {
  fetchMessage,
  fetchMessageBody,
  fetchThread,
  updateMessage,
} from '@/features/message-list/api';
import { MessageReader } from './MessageReader';
import { TooltipProvider } from '@/components/ui/tooltip';

vi.mock('@/features/compose/useComposeLauncher', () => ({
  useComposeLauncher: () => ({ launch: vi.fn() }),
}));

vi.mock('@/features/message-list/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/features/message-list/api')>();
  return {
    ...actual,
    fetchMessage: vi.fn(),
    fetchMessageBody: vi.fn(),
    fetchThread: vi.fn(),
    updateMessage: vi.fn(),
  };
});

const threadId = 'thread-1';

function summary(id: string, role: string, unread: boolean, minute: number): Schemas['MessageSummary'] {
  return {
    id,
    accountId: 'account-1',
    mailboxId: `${role}-1`,
    threadId,
    subject: 'Re: Chat',
    from: role === 'sent'
      ? { name: 'Me', email: 'me@example.com' }
      : { name: 'Alice', email: 'alice@example.com' },
    to: role === 'sent' ? [{ name: 'Alice', email: 'alice@example.com' }] : [],
    sentAt: `2026-12-01T10:${String(minute).padStart(2, '0')}:00Z`,
    receivedAt: `2026-12-01T10:${String(minute).padStart(2, '0')}:00Z`,
    size: 10,
    unread,
    marked: false,
    hasAttachments: false,
    bodyState: 'cached',
    mailboxRole: role,
    mailboxPath: role === 'sent' ? 'Sent' : 'INBOX',
    snippet: `${role} snippet ${minute}`,
  };
}

const summaries = [
  summary('m1', 'inbox', true, 0),
  summary('m2', 'sent', false, 5),
  summary('m3', 'inbox', false, 10),
];

function detail(id: string): Schemas['MessageDetail'] {
  const base = summaries.find((entry) => entry.id === id)!;
  return { ...base, attachments: [] };
}

describe('MessageReader conversation', () => {
  beforeEach(() => {
    vi.mocked(fetchMessage).mockImplementation(async (id) => detail(id));
    vi.mocked(fetchMessageBody).mockImplementation(async (id) => ({
      html: `<p>Body ${id}</p>`,
      text: `Body ${id}`,
      remoteImagesBlocked: false,
      attachments: [],
    }));
    vi.mocked(fetchThread).mockResolvedValue(summaries);
    vi.mocked(updateMessage).mockImplementation(async (id) => ({
      ...detail(id),
      unread: false,
    }));
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it('stacks all messages of the thread and expands the selected one', async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    render(
      <QueryClientProvider client={client}>
        <TooltipProvider>
          <MessageReader
            messageId="m1"
            onCloseMobile={() => undefined}
            onDeleted={() => undefined}
          />
        </TooltipProvider>
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(document.querySelector('iframe')?.getAttribute('srcdoc')).toContain('Body m1');
    });
    expect(screen.getByText('inbox snippet 10')).toBeInTheDocument();
    expect(screen.getByText('sent snippet 5')).toBeInTheDocument();
    expect(screen.getByText(/Sent|已发送/)).toBeInTheDocument();

    const pendingDetail = Promise.withResolvers<Schemas['MessageDetail']>();
    vi.mocked(fetchMessage).mockImplementation(async (id) =>
      id === 'm2' ? pendingDetail.promise : detail(id),
    );
    const sentRow = screen.getByRole('button', { name: /Me/ });
    await userEvent.click(sentRow);

    // The conversation stays mounted while the next message detail loads.
    expect(screen.getByText('inbox snippet 10')).toBeVisible();
    expect(vi.mocked(fetchMessage)).toHaveBeenCalledWith('m2');

    pendingDetail.resolve(detail('m2'));
    await waitFor(() => {
      expect(document.querySelector('iframe')?.getAttribute('srcdoc')).toContain('Body m2');
    });
  });
});
