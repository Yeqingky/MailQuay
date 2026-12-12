import '@/lib/i18n';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import { useMemo } from 'react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { useUiStore } from '@/stores/ui';
import { publishMailEvent } from '@/lib/events/bus';
import { patchMessageCaches } from './messageCache';
import type { ListMessagesParams, MessageSummary } from './api';
import { fetchMessages, messageKeys } from './api';
import { MessagesWorkspace, type WorkspaceQuery } from './MessagesWorkspace';
import { useMessageList } from './useMessages';
import { useMailListPreferences } from './useMailListPreferences';

vi.mock('@/features/message-view/MessageReader', () => ({
  MessageReader: ({ messageId }: { messageId: string }) => <div>reader:{messageId}</div>,
}));

vi.mock('@/features/compose/useComposeLauncher', () => ({
  useComposeLauncher: () => ({ launch: vi.fn() }),
}));

vi.mock('./useMailListPreferences', () => ({ useMailListPreferences: vi.fn() }));

vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>();
  return { ...actual, fetchMessages: vi.fn() };
});

const params = { view: 'all' as const, limit: 50 };
const unread = { view: 'unread' as const, limit: 50 };

function makeMessage(overrides: Partial<MessageSummary> & { id: string }): MessageSummary {
  return {
    accountId: 'acc-1',
    mailboxId: 'mb-1',
    subject: 'Subject',
    from: { name: 'Alice', email: 'alice@example.com' },
    receivedAt: '2026-10-20T10:00:00Z',
    size: 100,
    unread: true,
    marked: false,
    hasAttachments: false,
    bodyState: 'cached',
    ...overrides,
  };
}

/** Real list query so event handling can be asserted through fetchMessages. */
function LiveList({ params: scopeParams = params }: { params?: ListMessagesParams }) {
  const params = scopeParams;
  const list = useMessageList(params, true);
  const scope = useMemo(
    () => ({ params, matches: (message: MessageSummary) => message.unread }),
    [params],
  );
  return (
    <MessagesWorkspace
      title="Unread"
      messages={list.messages}
      query={{
        isPending: list.isPending,
        isError: list.isError,
        error: list.error,
        refetch: () => void list.refetch(),
        hasNextPage: false,
        isFetchingNextPage: false,
        fetchNextPage: () => undefined,
      }}
      showAccountBadge={false}
      emptyTitle="No messages"
      emptyBody="Nothing here"
      scope={scope}
    />
  );
}

const queryStub: WorkspaceQuery = {
  isPending: false,
  isError: false,
  error: undefined,
  refetch: vi.fn(),
  hasNextPage: false,
  isFetchingNextPage: false,
  fetchNextPage: vi.fn(),
};

function renderWorkspace(options: {
  messages: MessageSummary[];
  listParams?: ListMessagesParams;
  prependNewMessages: boolean;
  client?: QueryClient;
  resetKey?: string;
}) {
  vi.mocked(useMailListPreferences).mockReturnValue({
    prependNewMessages: options.prependNewMessages,
  });
  const client =
    options.client ?? new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const ui = (messages: MessageSummary[], resetKey = options.resetKey) => (
    <QueryClientProvider client={client}>
      <MessagesWorkspace
        title="Unread"
        messages={messages}
        query={queryStub}
        showAccountBadge={false}
        emptyTitle="No messages"
        emptyBody="Nothing here"
        resetKey={resetKey}
        scope={{
          params: options.listParams ?? unread,
          matches: (message) => message.unread && message.accountId === 'acc-1',
        }}
      />
    </QueryClientProvider>
  );
  const result = render(ui(options.messages));
  return {
    ...result,
    client,
    rerenderWith: (messages: MessageSummary[], resetKey?: string) =>
      result.rerender(ui(messages, resetKey)),
  };
}

describe('MessagesWorkspace selection', () => {
  beforeEach(() => {
    useUiStore.setState({ mobilePane: 'list' });
  });

  it('keeps the reader and the row when a read message is retained', async () => {
    const user = userEvent.setup();
    const message = makeMessage({ id: 'm1' });
    const view = renderWorkspace({
      messages: [message],
      prependNewMessages: true,
    });

    await user.click(screen.getByRole('button', { name: 'Open message from Alice' }));
    expect(screen.getByText('reader:m1')).toBeInTheDocument();

    view.rerenderWith([{ ...message, unread: false }]);

    expect(screen.getByText('reader:m1')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Open message from Alice' })).toBeInTheDocument();
  });

  it('renders snippet highlights instead of literal mark tags', () => {
    const message = makeMessage({ id: 'm1', snippet: 'the <mark>invoice</mark> is late' });
    const view = renderWorkspace({
      messages: [message],
      prependNewMessages: true,
    });

    expect(screen.getByText('invoice').tagName).toBe('MARK');
    expect(view.container.textContent).toContain('the invoice is late');
    expect(view.container.textContent).not.toContain('<mark>');
  });

  it('keeps a read row after closing the reader', async () => {
    const user = userEvent.setup();
    const message = makeMessage({ id: 'm1' });
    const view = renderWorkspace({
      messages: [message],
      prependNewMessages: true,
    });

    await user.click(screen.getByRole('button', { name: 'Open message from Alice' }));
    view.rerenderWith([{ ...message, unread: false }]);

    expect(screen.getByText('reader:m1')).toBeInTheDocument();
    await user.keyboard('{Escape}');
    expect(screen.queryByText('reader:m1')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Open message from Alice' })).toBeInTheDocument();
  });

  it('retains previously read rows after selecting another message', async () => {
    const user = userEvent.setup();
    const first = makeMessage({ id: 'm1' });
    const second = makeMessage({
      id: 'm2',
      from: { name: 'Bob', email: 'bob@example.com' },
      subject: 'Second',
    });
    const view = renderWorkspace({
      messages: [first, second],
      prependNewMessages: true,
    });

    await user.click(screen.getByRole('button', { name: 'Open message from Alice' }));
    view.rerenderWith([{ ...first, unread: false }, second]);
    expect(screen.getByRole('button', { name: 'Open message from Alice' })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Open message from Bob' }));

    expect(screen.getByRole('button', { name: 'Open message from Alice' })).toBeInTheDocument();
    expect(screen.getByText('reader:m2')).toBeInTheDocument();
  });

  it('clears the reader when the view key changes', async () => {
    const user = userEvent.setup();
    const message = makeMessage({ id: 'm1' });
    const view = renderWorkspace({
      messages: [message],
      prependNewMessages: true,
      resetKey: 'folder-a',
    });

    await user.click(screen.getByRole('button', { name: 'Open message from Alice' }));
    expect(screen.getByText('reader:m1')).toBeInTheDocument();

    view.rerenderWith([message], 'folder-b');

    expect(screen.queryByText('reader:m1')).not.toBeInTheDocument();
  });

  it.each([unread, { ...unread, accountId: 'acc-1', mailboxId: 'mb-1' }])(
    'refreshes $view only on re-entry for $mailboxId', async (scope) => {
      const client = new QueryClient({ defaultOptions: { queries: { staleTime: 60_000 } } });
      vi.mocked(useMailListPreferences).mockReturnValue({ prependNewMessages: !('mailboxId' in scope) });
      const initial = makeMessage({ id: 'old', subject: 'Initially unread' });
      const arrival = makeMessage({ id: 'new', subject: 'Just arrived' });
      vi.mocked(fetchMessages).mockResolvedValueOnce({ messages: [initial] }).mockResolvedValue({ messages: [arrival] });
      const ui = (visible: boolean) => (
        <QueryClientProvider client={client}>
          {visible && <LiveList params={scope} />}
        </QueryClientProvider>
      );
      const view = render(ui(true));
      await screen.findByText('Initially unread');
      await act(async () => {
        patchMessageCaches(client, (row) => ({ ...row, unread: false }));
        publishMailEvent('message.new', { messageId: arrival.id, message: arrival });
        publishMailEvent('mailbox.updated', { mailboxId: initial.mailboxId });
        publishMailEvent('stream.reconnected', {});
        await client.invalidateQueries({ queryKey: messageKeys.all });
      });
      expect(fetchMessages).toHaveBeenCalledTimes(1);
      expect(screen.getByText('Initially unread')).toBeInTheDocument();
      expect(screen.queryByText('Just arrived')).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: /new message/ })).not.toBeInTheDocument();
      view.rerender(ui(false));
      view.rerender(ui(true));
      await screen.findByText('Just arrived');
      expect(screen.queryByText('Initially unread')).not.toBeInTheDocument();
      expect(fetchMessages).toHaveBeenCalledTimes(2);
    },
  );

  it('queues new messages behind a notice when automatic insertion is off', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(messageKeys.list(params), {
      pages: [{ messages: [] }],
      pageParams: [undefined],
    });
    renderWorkspace({
      messages: [],
      listParams: params,
      prependNewMessages: false,
      client,
    });

    publishMailEvent('message.new', {
      accountId: 'acc-1',
      messageId: 'm3',
      message: makeMessage({ id: 'm3', subject: 'Arrived' }),
    });

    const notice = await screen.findByRole('button', { name: /1 new message/ });
    await userEvent.setup().click(notice);

    await waitFor(() => {
      const data = client.getQueryData<{ pages: { messages: MessageSummary[] }[] }>(
        messageKeys.list(params),
      );
      expect(data?.pages[0].messages.map((message) => message.id)).toEqual(['m3']);
    });
    expect(screen.queryByRole('button', { name: /new message/ })).not.toBeInTheDocument();
  });

  it('inserts new messages at the top when automatic insertion is on', async () => {
    vi.mocked(useMailListPreferences).mockReturnValue({
      prependNewMessages: true,
    });
    const existing = makeMessage({ id: 'm1' });
    vi.mocked(fetchMessages).mockResolvedValue({ messages: [existing] });
    const arrival = makeMessage({
      id: 'm3',
      from: { name: 'Carol', email: 'carol@example.com' },
      subject: 'Newest',
      receivedAt: '2026-10-21T10:00:00Z',
    });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    render(
      <QueryClientProvider client={client}>
        <LiveList />
      </QueryClientProvider>,
    );

    await screen.findByRole('button', { name: 'Open message from Alice' });
    const initialFetches = vi.mocked(fetchMessages).mock.calls.length;
    publishMailEvent('message.new', {
      accountId: 'acc-1',
      messageId: 'm3',
      message: arrival,
    });

    await waitFor(() => {
      const buttons = screen.getAllByRole('button', { name: /Open message from/ });
      expect(buttons[0]).toHaveAccessibleName('Open message from Carol');
      expect(buttons).toHaveLength(2);
    });
    // The summary is enough to render the row, so no detail or list request is
    // issued for a single new message.
    expect(vi.mocked(fetchMessages).mock.calls.length).toBe(initialFetches);
  });

  it('coalesces id-only events into a single list refresh', async () => {
    vi.mocked(fetchMessages).mockResolvedValue({ messages: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    render(
      <QueryClientProvider client={client}>
        <LiveList />
      </QueryClientProvider>,
    );
    await waitFor(() => expect(fetchMessages).toHaveBeenCalledTimes(1));

    for (let index = 0; index < 20; index += 1) {
      publishMailEvent('message.new', { accountId: 'acc-1', messageId: `legacy-${index}` });
    }

    await waitFor(() => expect(fetchMessages).toHaveBeenCalledTimes(2), { timeout: 3_000 });
    const settle = Promise.withResolvers<void>();
    setTimeout(settle.resolve, 200);
    await settle.promise;
    expect(fetchMessages).toHaveBeenCalledTimes(2);
  });

  it('refreshes the list once for a burst of bulk mailbox events', async () => {
    vi.mocked(fetchMessages).mockResolvedValue({ messages: [] });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    render(
      <QueryClientProvider client={client}>
        <LiveList />
      </QueryClientProvider>,
    );
    await waitFor(() => expect(fetchMessages).toHaveBeenCalledTimes(1));

    for (let index = 0; index < 30; index += 1) {
      publishMailEvent('mailbox.updated', {
        accountId: 'acc-1',
        mailboxId: 'mb-1',
        syncState: 'syncing',
        bulk: true,
      });
    }

    await waitFor(() => expect(fetchMessages).toHaveBeenCalledTimes(2), { timeout: 3_000 });
    const settle = Promise.withResolvers<void>();
    setTimeout(settle.resolve, 200);
    await settle.promise;
    expect(fetchMessages).toHaveBeenCalledTimes(2);
  });
});
