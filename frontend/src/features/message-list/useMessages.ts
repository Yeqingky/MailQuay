import { useInfiniteQuery, useQuery, type InfiniteData } from '@tanstack/react-query';
import { useId, useMemo } from 'react';
import {
  fetchMessage,
  fetchMessageBody,
  fetchMessages,
  fetchThread,
  messageKeys,
  type ListMessagesParams,
  type MessagePage,
} from './api';

export function useMessageList(params: ListMessagesParams, enabled = true) {
  const visit = useId();
  const unread = params.view === 'unread';
  const key = messageKeys.list(params);
  const query = useInfiniteQuery<
    MessagePage,
    Error,
    InfiniteData<MessagePage>,
    readonly unknown[],
    string | undefined
  >({
    queryKey: unread ? [...key, visit] : key,
    queryFn: ({ pageParam }) => fetchMessages({ ...params, cursor: pageParam }),
    initialPageParam: undefined,
    getNextPageParam: (lastPage) => lastPage.nextCursor || undefined,
    // Stop automatic refetches after the first page. Explicit pagination still
    // uses the original cursor and flag updates can patch individual rows.
    enabled: (query) => enabled && (!unread || query.state.data === undefined),
    ...(unread && { gcTime: 0 }),
  });

  const messages = useMemo(
    () => query.data?.pages.flatMap((page) => page.messages) ?? [],
    [query.data],
  );

  return { ...query, messages };
}

export function useMessageDetail(id: string | null) {
  return useQuery({
    queryKey: messageKeys.detail(id ?? ''),
    queryFn: () => {
      if (!id) throw new Error('No message selected');
      return fetchMessage(id);
    },
    enabled: Boolean(id),
  });
}

export function useMessageThread(threadId: string | null) {
  return useQuery({
    queryKey: messageKeys.thread(threadId ?? ''),
    queryFn: () => {
      if (!threadId) throw new Error('No thread selected');
      return fetchThread(threadId);
    },
    enabled: Boolean(threadId),
  });
}

export function useMessageBody(id: string | null, enabled = true) {
  return useQuery({
    queryKey: messageKeys.body(id ?? ''),
    queryFn: () => {
      if (!id) throw new Error('No message selected');
      return fetchMessageBody(id);
    },
    enabled: Boolean(id) && enabled,
    retry: 1,
  });
}
