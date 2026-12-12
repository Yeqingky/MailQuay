import { useCallback, useEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { MailSplit } from '@/components/layout/MailSplit';
import { MessageList } from './MessageList';
import { MessageReader } from '@/features/message-view/MessageReader';
import { useComposeLauncher } from '@/features/compose/useComposeLauncher';
import { ArchiveReader } from '@/features/archive/ArchivePage';
import { useDocumentTitle } from '@/hooks/useDocumentTitle';
import { useUiStore } from '@/stores/ui';
import { subscribeMailEvent, type MessageEventPayload } from '@/lib/events/bus';
import {
  fetchMessages,
  messageKeys,
  type ListMessagesParams,
  type MessageSummary,
} from './api';
import { readEventMessage } from './eventPayload';
import {
  compareMessageOrder,
  insertMessageIntoCache,
  patchMessageCaches,
} from './messageCache';
import { useMailListPreferences } from './useMailListPreferences';

export interface WorkspaceQuery {
  isPending: boolean;
  isError: boolean;
  error: unknown;
  refetch: () => void;
  hasNextPage: boolean;
  isFetchingNextPage: boolean;
  fetchNextPage: () => void;
}

/** Which messages belong in the mounted list, used for live inserts. */
export interface MessageListScope {
  params: ListMessagesParams;
  matches: (message: MessageSummary) => boolean;
}

interface Selection {
  id: string;
  isArchive: boolean;
}

// One list refresh per window, regardless of how many events arrive.
const LIST_REFRESH_MS = 1_500;

function mergePending(
  previous: MessageSummary[],
  incoming: MessageSummary[],
): MessageSummary[] {
  const next = [...previous];
  for (const message of incoming) {
    if (!next.some((entry) => entry.id === message.id)) next.push(message);
  }
  return next.sort(compareMessageOrder);
}

export function MessagesWorkspace({
  title,
  messages,
  query,
  showAccountBadge,
  emptyTitle,
  emptyBody,
  readOnly = false,
  errorTitle,
  scope,
  resetKey,
}: {
  title: string;
  messages: MessageSummary[];
  query: WorkspaceQuery;
  showAccountBadge: boolean;
  emptyTitle: string;
  emptyBody: string;
  readOnly?: boolean;
  errorTitle?: string;
  scope?: MessageListScope;
  resetKey?: string;
}) {
  const [selection, setSelection] = useState<Selection | null>(null);
  const [pending, setPending] = useState<MessageSummary[]>([]);
  const setMobilePane = useUiStore((state) => state.setMobilePane);
  const { launch } = useComposeLauncher();
  const { prependNewMessages } = useMailListPreferences();
  const queryClient = useQueryClient();
  useDocumentTitle(title);

  const messagesRef = useRef(messages);
  useEffect(() => {
    messagesRef.current = messages;
  }, [messages]);
  const pendingRef = useRef(pending);
  useEffect(() => {
    pendingRef.current = pending;
  }, [pending]);

  const unreadOnly = scope?.params.view === 'unread';

  // Switching folder, account, or filter must not carry the old selection or
  // its queued new messages into the next view.
  useEffect(() => {
    setSelection(null);
    setPending([]);
  }, [resetKey]);

  // A background refetch may already contain queued arrivals; do not show
  // them twice once they appear in the list.
  useEffect(() => {
    if (pending.length === 0) return;
    const present = new Set(messages.map((message) => message.id));
    if (pending.some((message) => present.has(message.id))) {
      setPending((previous) => previous.filter((message) => !present.has(message.id)));
    }
  }, [messages, pending]);

  const closeSelection = useCallback(() => {
    setSelection(null);
    setMobilePane('list');
  }, [setMobilePane]);

  const mergeIncoming = useCallback(
    (incoming: MessageSummary[]) => {
      if (!scope || incoming.length === 0) return;
      if (prependNewMessages) {
        for (const message of incoming) {
          insertMessageIntoCache(queryClient, scope.params, message);
        }
        return;
      }
      setPending((previous) => mergePending(previous, incoming));
    },
    [prependNewMessages, queryClient, scope],
  );

  useEffect(() => {
    if (!scope) return;
    const unsubscribeRemoved = subscribeMailEvent<MessageEventPayload>(
      'message.removed',
      (payload) => {
        if (!payload?.messageId) return;
        if (unreadOnly) {
          patchMessageCaches(queryClient, (row) => row.id === payload.messageId ? null : row);
        }
        setPending((previous) => previous.filter((message) => message.id !== payload.messageId));
        setSelection((previous) => (previous?.id === payload.messageId ? null : previous));
      },
    );
    // Unread lists retain their loaded rows until the next visit.
    if (unreadOnly) return unsubscribeRemoved;
    let timer: number | undefined;
    let disposed = false;

    const isKnown = (id: string) =>
      messagesRef.current.some((message) => message.id === id) ||
      pendingRef.current.some((message) => message.id === id);

    // Bulk syncs and id-only events can change many rows at once. Coalesce the
    // list refresh into one request per window instead of fetching one message
    // detail per event.
    const scheduleRefresh = () => {
      if (timer !== undefined) return;
      timer = window.setTimeout(() => {
        timer = undefined;
        if (disposed) return;
        void queryClient.invalidateQueries({ queryKey: messageKeys.list(scope.params) });
      }, LIST_REFRESH_MS);
    };

    const accept = (message: MessageSummary) => {
      if (!scope.matches(message) || isKnown(message.id)) return;
      if (prependNewMessages) {
        if (!insertMessageIntoCache(queryClient, scope.params, message)) scheduleRefresh();
        return;
      }
      setPending((previous) => mergePending(previous, [message]));
    };

    const unsubscribeNew = subscribeMailEvent<MessageEventPayload>('message.new', (payload) => {
      if (!payload) return;
      if (
        scope.params.accountId &&
        payload.accountId &&
        payload.accountId !== scope.params.accountId
      ) {
        return;
      }
      const message = readEventMessage(payload.message);
      if (message) {
        accept(message);
        return;
      }
      scheduleRefresh();
    });
    // A bulk import announces the mailbox, not each message; refresh the
    // visible page at most once per interval so history appears progressively.
    const unsubscribeMailbox = subscribeMailEvent<MessageEventPayload>(
      'mailbox.updated',
      (payload) => {
        if (!payload) return;
        if (scope.params.mailboxId && payload.mailboxId !== scope.params.mailboxId) return;
        if (
          scope.params.accountId &&
          payload.accountId &&
          payload.accountId !== scope.params.accountId
        ) {
          return;
        }
        scheduleRefresh();
      },
    );
    // A reconnect can miss events beyond the replay window. Compare the first
    // page again and route whatever is missing through the same preference.
    const unsubscribeReconnect = subscribeMailEvent('stream.reconnected', () => {
      void (async () => {
        const page = await fetchMessages({ ...scope.params, limit: 50 }).catch(() => null);
        if (disposed || !page) return;
        const fresh = page.messages.filter(
          (message) => scope.matches(message) && !isKnown(message.id),
        );
        mergeIncoming(fresh);
      })();
    });

    return () => {
      disposed = true;
      if (timer !== undefined) window.clearTimeout(timer);
      unsubscribeNew();
      unsubscribeMailbox();
      unsubscribeRemoved();
      unsubscribeReconnect();
    };
  }, [mergeIncoming, prependNewMessages, queryClient, scope, unreadOnly]);

  const showPending = () => {
    if (!scope) return;
    for (const message of pending) {
      insertMessageIntoCache(queryClient, scope.params, message);
    }
    setPending([]);
    void queryClient.invalidateQueries({ queryKey: messageKeys.list(scope.params) });
  };

  const selectMessage = useCallback(
    (id: string) => {
      const summary = messages.find((message) => message.id === id) ?? null;
      setSelection({ id, isArchive: summary?.isArchive === true });
      setMobilePane('reader');
    },
    [messages, setMobilePane],
  );

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey) return;
      const target = event.target;
      if (
        target instanceof HTMLElement &&
        (target.matches('input, textarea, select, [contenteditable="true"]') ||
          target.closest('[role="dialog"]') !== null)
      ) {
        return;
      }
      if (document.querySelector('[role="dialog"], [role="listbox"], [role="menu"]')) return;
      const key = event.key.toLowerCase();
      if (key === 'j' || key === 'arrowdown') {
        event.preventDefault();
        const index = messages.findIndex((message) => message.id === selection?.id);
        const next = messages[Math.min(messages.length - 1, index + 1)];
        if (next) {
          selectMessage(next.id);
        }
      } else if (key === 'k' || key === 'arrowup') {
        event.preventDefault();
        const index = messages.findIndex((message) => message.id === selection?.id);
        const previous = messages[Math.max(0, (index === -1 ? 0 : index) - 1)];
        if (previous) {
          selectMessage(previous.id);
        }
      } else if (event.key === 'Escape') {
        closeSelection();
      } else if (key === 'c') {
        event.preventDefault();
        void launch({ mode: 'new' });
      } else if (event.key === '/') {
        event.preventDefault();
        document.getElementById('global-search-trigger')?.click();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [closeSelection, messages, launch, selectMessage, selection?.id]);

  return (
    <MailSplit
      hasSelection={selection !== null}
      list={
        <MessageList
          title={title}
          messages={messages}
          isLoading={query.isPending}
          isError={query.isError}
          error={query.error}
          onRetry={() => query.refetch()}
          hasNextPage={query.hasNextPage}
          isFetchingNextPage={query.isFetchingNextPage}
          onLoadMore={() => query.fetchNextPage()}
          selectedId={selection?.id ?? null}
          onSelect={selectMessage}
          showAccountBadge={showAccountBadge}
          emptyTitle={emptyTitle}
          emptyBody={emptyBody}
          errorTitle={errorTitle}
          pendingCount={pending.length}
          onShowPending={showPending}
        />
      }
      reader={
        selection ? (
          selection.isArchive ? (
            <ArchiveReader
              key={selection.id}
              archiveId={selection.id}
              onBack={closeSelection}
            />
          ) : (
            <MessageReader
              key={selection.id}
              messageId={selection.id}
              readOnly={readOnly}
              onCloseMobile={closeSelection}
              onDeleted={closeSelection}
            />
          )
        ) : null
      }
    />
  );
}
