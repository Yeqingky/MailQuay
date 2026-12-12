import '@/lib/i18n';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, it, vi } from 'vitest';
import { accountKeys } from '@/features/accounts/api';
import { settingsKeys } from '@/features/settings/api';
import { ComposeForm } from './ComposeForm';
import { createDraft, draftKeys, fetchDraft, updateDraft, type Draft } from './draft-api';

vi.mock('./draft-api', async (original) => ({
  ...(await original<typeof import('./draft-api')>()),
  createDraft: vi.fn(), updateDraft: vi.fn(), fetchDraft: vi.fn(),
}));

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

it('keeps the editable DOM and recent input when an earlier save completes', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(accountKeys.list, [{ id: 'a', name: 'Sender', email: 'a@example.com' }]);
  client.setQueryData(settingsKeys.detail, { timezone: 'UTC' });
  const first = Promise.withResolvers<Draft>();
  vi.mocked(createDraft).mockReturnValue(first.promise);
  const saved = { id: 'd', revision: 1, updatedAt: new Date().toISOString() } as Draft;
  vi.mocked(updateDraft).mockResolvedValue({ ...saved, revision: 2 });
  const { container } = render(
    <MemoryRouter><QueryClientProvider client={client}>
      <ComposeForm seed={{ mode: 'new' }} variant="overlay" onClose={vi.fn()} />
    </QueryClientProvider></MemoryRouter>,
  );
  const editor = await waitFor(() => {
    const node = container.querySelector('[contenteditable="true"]');
    if (!(node instanceof HTMLElement)) throw new Error('missing editor');
    return node;
  });
  vi.useFakeTimers();
  editor.innerHTML = '<p>first</p>';
  fireEvent.input(editor);
  await act(() => vi.advanceTimersByTimeAsync(2000));
  editor.innerHTML = '<p>latest</p>';
  fireEvent.input(editor);
  await act(async () => { first.resolve(saved); await first.promise; });
  expect(editor.isConnected).toBe(true);
  expect(editor.textContent).toBe('latest');
  await act(() => vi.advanceTimersByTimeAsync(2000));
  expect(updateDraft).toHaveBeenCalledWith('d', expect.objectContaining({bodyHtml: '<p>latest</p>', revision: 1}));
});

it('includes the quoted original in HTML and prefixes each plain-text line', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(accountKeys.list, [{ id: 'a', name: 'Sender', email: 'a@example.com' }]);
  client.setQueryData(settingsKeys.detail, { timezone: 'UTC' });
  const original = { accountId: 'a', from: { email: 'bob@example.com' }, subject: 'Topic', receivedAt: new Date().toISOString() };
  const { container } = render(
    <MemoryRouter><QueryClientProvider client={client}>
      <ComposeForm seed={{ mode: 'reply', message: original as import('@/lib/api/client').Schemas['MessageDetail'], messageBodyText: 'one\ntwo' }} variant="overlay" onClose={vi.fn()} />
    </QueryClientProvider></MemoryRouter>,
  );
  await waitFor(() => expect(container.querySelector('blockquote')).toHaveTextContent('one two'));
  vi.useFakeTimers();
  vi.mocked(createDraft).mockResolvedValue({ id: 'reply', revision: 1, updatedAt: new Date().toISOString() } as Draft);
  fireEvent.input(container.querySelector('[contenteditable="true"]')!);
  await act(() => vi.advanceTimersByTimeAsync(2000));
  expect(createDraft).toHaveBeenLastCalledWith(expect.objectContaining({
    subject: 'Re: Topic', bodyHtml: expect.stringContaining('<blockquote>'), bodyText: expect.stringContaining('> one\n> two'),
  }));
});

it('applies a newer saved draft as a whole and protects pending local input', async () => {
  let channel: BroadcastChannel;
  vi.stubGlobal('BroadcastChannel', class {
    constructor() { channel = this as unknown as BroadcastChannel; }
    postMessage() {}
    close() {}
  });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(accountKeys.list, [
    { id: 'a', name: 'First', email: 'a@example.com' },
    { id: 'b', name: 'Second', email: 'b@example.com' },
  ]);
  client.setQueryData(settingsKeys.detail, { timezone: 'UTC' });
  const initial = {
    id: 'shared', accountId: 'a', subject: 'Original', revision: 1,
    bodyText: 'first', bodyHtml: '<p>first</p>', updatedAt: new Date().toISOString(),
  } as Draft;
  client.setQueryData(draftKeys.detail(initial.id), initial);
  const saved = {
    ...initial, accountId: 'b', subject: 'Changed', revision: 2,
    bodyText: 'second', bodyHtml: '', cc: ['cc@example.com'],
    attachments: [{ id: 'file', filename: 'updated.pdf', size: 23, contentType: 'application/pdf' }],
  } as Draft;
  vi.mocked(fetchDraft).mockResolvedValue(saved);
  const { container, findByText } = render(
    <MemoryRouter><QueryClientProvider client={client}>
      <ComposeForm seed={{ mode: 'new', draftId: initial.id }} variant="overlay" onClose={vi.fn()} />
    </QueryClientProvider></MemoryRouter>,
  );
  const editor = () => container.querySelector('[contenteditable="true"]')!;
  await waitFor(() => expect(editor()).toHaveTextContent('first'));
  const broadcast = (revision: number) => act(() => {
    channel.onmessage?.(new MessageEvent('message', { data: {
      type: 'draft-saved', draftId: initial.id, revision,
    } }));
  });
  broadcast(2);
  await findByText('updated.pdf');
  expect(editor()).toHaveTextContent('second');
  expect(client.getQueryData(draftKeys.detail(initial.id))).toMatchObject(saved);
  vi.useFakeTimers();
  vi.mocked(updateDraft).mockResolvedValue({ ...saved, revision: 3 });
  editor().innerHTML = '<p>local</p>';
  fireEvent.input(editor());
  broadcast(3);
  await act(() => vi.advanceTimersByTimeAsync(2000));
  expect(updateDraft).toHaveBeenLastCalledWith('shared', expect.objectContaining({
    revision: 2, accountId: 'b', attachmentIds: ['file'], bodyHtml: '<p>local</p>',
  }));
});
