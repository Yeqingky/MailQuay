import { useMutation, useQueryClient } from '@tanstack/react-query';
import { motion } from 'motion/react';
import { useTranslation } from 'react-i18next';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import {
  Archive,
  ArrowLeft,
  Download,
  Paperclip,
  Reply,
  Send,
  Star,
  Trash2,
  ImageOff,
  Info,
} from 'lucide-react';
import { SenderAvatar } from '@/components/common/SenderAvatar';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { ScrollArea } from '@/components/ui/scroll-area';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { ErrorState, LoadingState } from '@/components/common/States';
import { ConfirmDialog } from '@/components/common/ConfirmDialog';
import { toast } from '@/components/ui/toast';
import { useErrorMessage } from '@/hooks/useErrorMessage';
import { formatAddress, formatAddressList } from '@/lib/mail/address';
import { formatBytes, formatDate } from '@/lib/format';
import {
  archiveMessage,
  deleteMessage,
  updateMessage,
  messageKeys,
  type MessageDetail,
  type MessageSummary,
} from '@/features/message-list/api';
import { useMessageBody, useMessageDetail, useMessageThread } from '@/features/message-list/useMessages';
import { patchMessageCaches } from '@/features/message-list/messageCache';
import { readEventMessage } from '@/features/message-list/eventPayload';
import { subscribeMailEvent, type MessageEventPayload } from '@/lib/events/bus';
import { MailFrame, useMailFrame } from './SafeMailFrame';
import { messageAttachmentUrl, messageRawUrl } from './downloads';
import { useCidImages } from './useCidImages';
import { useComposeLauncher } from '@/features/compose/useComposeLauncher';
import { isSenderImagesAllowed, allowSenderImages } from '@/lib/mail/remoteImages';
import { useUiStore } from '@/stores/ui';

const ROLE_LABEL_KEYS: Record<string, string> = {
  inbox: 'nav.inbox',
  sent: 'nav.sent',
  drafts: 'nav.drafts',
  trash: 'nav.trash',
  junk: 'nav.junk',
  archive: 'nav.archive',
};

function messageTime(summary: MessageSummary): number {
  const raw = summary.sentAt ?? summary.receivedAt;
  const parsed = raw ? Date.parse(raw) : 0;
  return Number.isNaN(parsed) ? 0 : parsed;
}

/** Conversations are shown in the order the mail was written. */
function sortedThread(messages: MessageSummary[]): MessageSummary[] {
  return [...messages].sort((a, b) => messageTime(a) - messageTime(b));
}

function DetailRow({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex gap-3 text-xs">
      <dt className="w-20 shrink-0 text-muted-foreground">{label}</dt>
      <dd className="min-w-0 break-words">{children}</dd>
    </div>
  );
}

function ConversationRow({
  summary,
  onOpen,
}: {
  summary: MessageSummary;
  onOpen: () => void;
}) {
  const { t, i18n } = useTranslation();
  const roleKey = summary.mailboxRole ? ROLE_LABEL_KEYS[summary.mailboxRole] : undefined;
  const roleLabel = roleKey ? t(roleKey) : summary.mailboxPath;
  const sender = summary.from?.name || summary.from?.email || t('common.none');
  const time = formatDate(summary.sentAt ?? summary.receivedAt, i18n.language, undefined, {
    dateStyle: 'medium',
    timeStyle: 'short',
  });
  const recipientLine =
    summary.mailboxRole === 'sent' && summary.to?.length
      ? `${t('common.to')}: ${formatAddressList(summary.to, i18n.language)}`
      : '';

  return (
    <button
      type="button"
      onClick={onOpen}
      className="flex w-full items-start gap-3 rounded-xl border bg-card px-3 py-2.5 text-left transition-colors hover:bg-accent/40"
    >
      <SenderAvatar
        className="mt-0.5 size-8 shrink-0"
        name={summary.from?.name}
        email={summary.from?.email}
        fallback={summary.subject}
      />
      <div className="min-w-0 flex-1">
        <div className="flex items-baseline gap-2">
          {summary.unread ? (
            <span className="size-1.5 shrink-0 rounded-full bg-primary" aria-hidden="true" />
          ) : null}
          <p className={`truncate text-sm ${summary.unread ? 'font-semibold' : 'font-medium'}`}>
            {sender}
          </p>
          <span className="ml-auto shrink-0 text-xs text-muted-foreground">{time}</span>
          {roleLabel ? (
            <Badge variant="outline" className="shrink-0 text-[10px] font-normal">
              {roleLabel}
            </Badge>
          ) : null}
        </div>
        <p className="mt-0.5 truncate text-xs text-muted-foreground">
          {summary.snippet || recipientLine}
        </p>
      </div>
    </button>
  );
}

function MessageHeader({
  message,
  detailsOpen,
  onToggleDetails,
}: {
  message: MessageDetail;
  detailsOpen: boolean;
  onToggleDetails: () => void;
}) {
  const { t, i18n } = useTranslation();

  return (
    <>
      <div className="flex items-start gap-3">
        <SenderAvatar
          className="mt-0.5 size-9 shrink-0"
          name={message.from?.name}
          email={message.from?.email}
          fallback={message.subject}
        />
        <div className="min-w-0 flex-1">
          <p className="text-sm text-muted-foreground">
            {formatAddress(message.from)}
            {message.accountEmail ? ` · ${message.accountEmail}` : ''}
          </p>
          <p className="mt-0.5 text-xs text-muted-foreground">
            {t('common.to')}: {formatAddressList(message.to, i18n.language) || t('common.none')}
            {message.cc && message.cc.length > 0
              ? ` · ${t('common.cc')}: ${formatAddressList(message.cc, i18n.language)}`
              : null}
          </p>
        </div>
        <div className="flex shrink-0 flex-col items-end gap-1">
          <p className="whitespace-nowrap text-xs text-muted-foreground">
            {formatDate(message.receivedAt ?? message.sentAt, i18n.language, undefined, {
              dateStyle: 'medium',
              timeStyle: 'short',
            })}
          </p>
          <div className="flex flex-wrap items-center justify-end gap-1">
            {message.mailboxRole && ROLE_LABEL_KEYS[message.mailboxRole] ? (
              <Badge variant="outline">{t(ROLE_LABEL_KEYS[message.mailboxRole])}</Badge>
            ) : message.mailboxPath ? (
              <Badge variant="outline">{message.mailboxPath}</Badge>
            ) : null}
            {message.marked ? (
              <Badge variant="outline">
                <Star className="size-3 fill-current" aria-hidden="true" />
                {t('mail.markedIndicator')}
              </Badge>
            ) : null}
            {message.preserved ? (
              <Badge variant="secondary">{t('mail.preservedIndicator')}</Badge>
            ) : null}
            <Button
              variant="ghost"
              size="sm"
              className="h-7 px-2 text-xs"
              onClick={onToggleDetails}
              aria-expanded={detailsOpen}
            >
              <Info className="size-3.5" aria-hidden="true" />
              {detailsOpen ? t('reader.hideDetails') : t('reader.showDetails')}
            </Button>
          </div>
        </div>
      </div>

      {detailsOpen ? (
        <div className="mt-2 space-y-1.5 rounded-lg border bg-muted/30 p-3">
          <DetailRow label={t('common.from')}>{formatAddress(message.from)}</DetailRow>
          <DetailRow label={t('common.to')}>
            {formatAddressList(message.to, i18n.language) || t('common.none')}
          </DetailRow>
          {message.bcc && message.bcc.length > 0 ? (
            <DetailRow label={t('common.bcc')}>
              {formatAddressList(message.bcc, i18n.language)}
            </DetailRow>
          ) : null}
          {message.messageIdHeader ? (
            <DetailRow label={t('reader.messageId')}>{message.messageIdHeader}</DetailRow>
          ) : null}
          {message.mailboxPath ? (
            <DetailRow label={t('archive.originalMailbox')}>{message.mailboxPath}</DetailRow>
          ) : null}
          <DetailRow label={t('common.size')}>{formatBytes(message.size, i18n.language)}</DetailRow>
        </div>
      ) : null}

      {message.preserved ? (
        <p className="mt-2 rounded-md border border-border bg-muted/40 px-3 py-2 text-xs text-muted-foreground">
          {t('reader.preserved')}
        </p>
      ) : null}
    </>
  );
}

function MessageAttachments({
  messageId,
  attachments,
}: {
  messageId: string;
  attachments: NonNullable<MessageDetail['attachments']>;
}) {
  const { t, i18n } = useTranslation();
  if (attachments.length === 0) {
    return null;
  }

  return (
    <div className="mt-3">
      <p className="mb-1.5 text-xs font-medium text-muted-foreground">
        {t('reader.attachmentsTitle')}
      </p>
      <ul className="flex flex-wrap gap-2">
        {attachments.map((attachment) => (
          <li key={attachment.id}>
            <a
              href={messageAttachmentUrl(messageId, attachment.id)}
              className="flex max-w-72 items-center gap-2 rounded-lg border bg-card px-2.5 py-1.5 text-xs hover:bg-accent"
              aria-label={t('reader.downloadAttachment', { name: attachment.filename })}
            >
              <Paperclip className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
              <span className="min-w-0 truncate">{attachment.filename}</span>
              <span className="shrink-0 text-muted-foreground">
                {formatBytes(attachment.size, i18n.language)}
              </span>
              <Download className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
            </a>
          </li>
        ))}
      </ul>
    </div>
  );
}

function RemoteImagesBar({
  blocked,
  onAllow,
}: {
  blocked: number;
  onAllow: () => void;
}) {
  const { t } = useTranslation();
  return (
    <div className="flex flex-wrap items-center gap-2 border-b bg-muted/40 px-4 py-2 text-xs md:px-6">
      <ImageOff className="size-3.5 text-muted-foreground" aria-hidden="true" />
      <span className="text-muted-foreground">
        {t('reader.remoteImagesBlockedCount', { count: blocked })}
      </span>
      <Button variant="outline" size="sm" className="ml-auto h-7 text-xs" onClick={onAllow}>
        {t('reader.loadRemoteImages')}
      </Button>
    </div>
  );
}

function BodyPane({
  className,
  pending,
  hasBody,
  documentHtml,
  error,
  onRetry,
}: {
  className: string;
  pending: boolean;
  hasBody: boolean;
  documentHtml: string;
  error: unknown;
  onRetry: () => void;
}) {
  const { t } = useTranslation();
  return (
    <div className={className}>
      {!hasBody ? (
        pending ? (
          <LoadingState label={t('reader.bodyLoading')} />
        ) : (
          <ErrorState
            title={t('reader.bodyErrorTitle')}
            error={error}
            onRetry={onRetry}
          />
        )
      ) : (
        <MailFrame
          documentHtml={documentHtml}
          title={t('mail.readerPane')}
          className="h-full w-full rounded-xl border bg-card"
        />
      )}
    </div>
  );
}

export function MessageReader({
  messageId,
  onCloseMobile,
  onDeleted,
  readOnly = false,
}: {
  messageId: string;
  onCloseMobile: () => void;
  onDeleted: () => void;
  readOnly?: boolean;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const messageError = useErrorMessage();
  const { launch } = useComposeLauncher();
  const [expandedId, setExpandedId] = useState(messageId);
  // Keep the conversation mounted while the next expanded message loads; its
  // detail query is briefly pending, and dropping the thread id would collapse
  // the whole view into a loading state.
  const [threadId, setThreadId] = useState<string | null>(null);
  const detail = useMessageDetail(expandedId);
  const body = useMessageBody(expandedId);
  const thread = useMessageThread(threadId);
  const threadMessages = thread.data ? sortedThread(thread.data) : null;
  const conversationMessages =
    threadMessages !== null && threadMessages.length > 1 ? threadMessages : null;
  const [detailsOpen, setDetailsOpen] = useState(false);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [allowed, setAllowed] = useState(false);
  const autoLoadRemoteImages = useUiStore((state) => state.autoLoadRemoteImages);
  const markedReadRef = useRef(new Set<string>());

  const message = detail.data;
  const activeId = message?.id ?? expandedId;
  const inTrash = message?.mailboxRole === 'trash';
  const canModify = !readOnly && message?.mailboxRole !== 'sent';
  const senderEmail = message?.from?.email;
  // Derive the consent during render so the first frame already reflects the
  // stored sender choice. A post-mount state flip would race the srcdoc load.
  const allowRemoteImages =
    autoLoadRemoteImages || allowed || isSenderImagesAllowed(senderEmail);

  useEffect(() => {
    setExpandedId(messageId);
  }, [messageId]);

  useEffect(() => {
    if (detail.data?.threadId) setThreadId(detail.data.threadId);
  }, [detail.data?.threadId]);

  useEffect(() => {
    setDetailsOpen(false);
  }, [expandedId]);

  // The selected list row may be a deduped copy that the conversation omits;
  // fall back to the newest message of the thread in that case.
  useEffect(() => {
    if (!threadMessages || threadMessages.length === 0) return;
    if (threadMessages.some((entry) => entry.id === expandedId)) return;
    setExpandedId(threadMessages[threadMessages.length - 1].id);
  }, [expandedId, threadMessages]);

  const patchThread = (updater: (summary: MessageSummary) => MessageSummary | null) => {
    if (!threadId) return;
    queryClient.setQueryData<MessageSummary[]>(messageKeys.thread(threadId), (previous) => {
      if (!previous) return previous;
      return previous.map(updater).filter((entry): entry is MessageSummary => entry !== null);
    });
  };

  const applyUpdate = (update: { unread?: boolean; marked?: boolean }) => {
    if (!message) return;
    queryClient.setQueryData<MessageDetail>(messageKeys.detail(message.id), {
      ...message,
      ...update,
    });
    patchMessageCaches(queryClient, (summary) =>
      summary.id === message.id ? { ...summary, ...update } : summary,
    );
    patchThread((summary) =>
      summary.id === message.id ? { ...summary, ...update } : summary,
    );
    return { id: message.id, unread: message.unread, marked: message.marked };
  };

  const update = useMutation({
    mutationFn: (patch: { unread?: boolean; marked?: boolean }) =>
      updateMessage(activeId, patch),
    onMutate: (patch) => applyUpdate(patch),
    onError: (error, patch, previous) => {
      // An unread list stays mounted without refetching after invalidation.
      if (previous) {
        patchMessageCaches(queryClient, (row) => {
          if (row.id !== previous.id) return row;
          return {
            ...row,
            unread: row.unread === patch.unread ? previous.unread : row.unread,
            marked: row.marked === patch.marked ? previous.marked : row.marked,
          };
        });
      }
      toast(t('common.updateFailed'), {
        description: messageError(error),
        variant: 'destructive',
      });
      void queryClient.invalidateQueries({ queryKey: messageKeys.all });
    },
    onSuccess: (updated) => {
      // Flag updates do not change attachments. Keep a cached non-empty list
      // when the response omits it or returns an empty list.
      queryClient.setQueryData<MessageDetail>(messageKeys.detail(updated.id), (previous) => {
        if (!previous) return updated;
        return {
          ...previous,
          ...updated,
          attachments: updated.attachments?.length
            ? updated.attachments
            : (previous.attachments ?? updated.attachments),
        };
      });
      patchThread((summary) =>
        summary.id === updated.id
          ? { ...summary, unread: updated.unread, marked: updated.marked }
          : summary,
      );
    },
  });

  useEffect(() => {
    if (readOnly || message?.mailboxRole === 'sent') return;
    if (!message || !message.unread || markedReadRef.current.has(message.id)) return;
    markedReadRef.current.add(message.id);
    update.mutate({ unread: false });
    // The mutation object is stable enough here; this runs once per expanded message.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [message?.id, message?.mailboxRole, message?.unread, readOnly]);

  useEffect(() => {
    if (!threadId) return;
    const key = messageKeys.thread(threadId);
    let refreshTimer: number | undefined;
    // The server owns conversation dedupe: a new message or copy may replace
    // an existing card, so refetch the thread at most once per window instead
    // of appending by row id.
    const scheduleRefresh = () => {
      if (refreshTimer !== undefined) return;
      refreshTimer = window.setTimeout(() => {
        refreshTimer = undefined;
        void queryClient.invalidateQueries({ queryKey: key });
      }, 1_000);
    };
    const unsubscribeNew = subscribeMailEvent<MessageEventPayload>('message.new', (payload) => {
      const summary = readEventMessage(payload?.message);
      if (!summary || summary.threadId !== threadId) return;
      scheduleRefresh();
    });
    const unsubscribeRemoved = subscribeMailEvent<MessageEventPayload>('message.removed', () => {
      scheduleRefresh();
    });
    // Bulk syncs announce the mailbox instead of each message; refresh the
    // open conversation when the account matches.
    const unsubscribeMailbox = subscribeMailEvent<MessageEventPayload>(
      'mailbox.updated',
      (payload) => {
        if (!payload) return;
        if (message?.accountId && payload.accountId && payload.accountId !== message.accountId) {
          return;
        }
        scheduleRefresh();
      },
    );
    const unsubscribeReconnect = subscribeMailEvent('stream.reconnected', () => {
      void queryClient.invalidateQueries({ queryKey: key });
    });
    return () => {
      if (refreshTimer !== undefined) window.clearTimeout(refreshTimer);
      unsubscribeNew();
      unsubscribeRemoved();
      unsubscribeMailbox();
      unsubscribeReconnect();
    };
  }, [message?.accountId, queryClient, threadId]);

  const archive = useMutation({
    mutationFn: () => archiveMessage(activeId),
    onSuccess: () => {
      toast(t('reader.archiveSuccess'));
      void queryClient.invalidateQueries({ queryKey: ['archive'] });
    },
    onError: (error) =>
      toast(t('common.updateFailed'), { description: messageError(error), variant: 'destructive' }),
  });

  const remove = useMutation({
    mutationFn: () => deleteMessage(activeId),
    onSuccess: () => {
      toast(t('mail.deleteSuccess'));
      patchMessageCaches(queryClient, (summary) =>
        summary.id === activeId ? null : summary,
      );
      let remaining: MessageSummary[] | undefined;
      if (threadId) {
        queryClient.setQueryData<MessageSummary[]>(messageKeys.thread(threadId), (previous) => {
          if (!previous) return previous;
          remaining = previous.filter((entry) => entry.id !== activeId);
          return remaining;
        });
      }
      void queryClient.invalidateQueries({ queryKey: messageKeys.all });
      void queryClient.invalidateQueries({ queryKey: ['mailboxes'] });
      setDeleteOpen(false);
      if (remaining && remaining.length > 0) {
        setExpandedId(remaining[remaining.length - 1].id);
      } else {
        onDeleted();
      }
    },
    onError: (error) =>
      toast(t('common.deleteFailed'), { description: messageError(error), variant: 'destructive' }),
  });

  const imageAttachments =
    message?.attachments?.length ? message.attachments : body.data?.attachments;
  const cidImages = useCidImages(detail.data?.id, imageAttachments);
  const frame = useMailFrame({
    html: body.data?.html,
    text: body.data?.text,
    allowRemoteImages,
    cidImages,
  });

  if (!message && !threadMessages) {
    if (detail.isPending) {
      return <LoadingState label={t('reader.loading')} />;
    }
    return (
      <ErrorState
        title={t('reader.errorTitle')}
        error={detail.error}
        onRetry={() => void detail.refetch()}
      />
    );
  }

  const attachments = (message?.attachments ?? body.data?.attachments ?? []).filter(
    (attachment) => !(attachment.contentId && attachment.contentType.startsWith('image/')),
  );
  const reply = (mode: 'reply' | 'forward') => {
    if (!message) return;
    void launch({
      mode,
      message,
      messageBodyHtml: body.data?.html,
      messageBodyText: body.data?.text,
      accountId: message.accountId,
    });
  };

  const allowImages = () => {
    allowSenderImages(senderEmail);
    setAllowed(true);
    toast(t('reader.imagesAllowed'));
  };

  const remoteBar =
    frame.blockedRemoteImages > 0 && !allowRemoteImages ? (
      <RemoteImagesBar blocked={frame.blockedRemoteImages} onAllow={allowImages} />
    ) : null;

  const bodyPane = (className: string) => (
    <BodyPane
      className={className}
      pending={body.isPending}
      hasBody={Boolean(body.data)}
      documentHtml={frame.documentHtml}
      error={body.error}
      onRetry={() => void body.refetch()}
    />
  );

  const openMessage = (id: string) => {
    setExpandedId(id);
    setDetailsOpen(false);
  };

  return (
    <motion.div
      initial={{ opacity: 0.4, y: 6 }}
      animate={{ opacity: 1, y: 0 }}
      transition={{ duration: 0.16, ease: [0.16, 1, 0.3, 1] }}
      className="flex h-full min-h-0 flex-col bg-background"
    >
      <div className="flex h-12 shrink-0 items-center gap-1 border-b px-2 md:h-14 md:px-3">
        <Button
          variant="ghost"
          size="icon-sm"
          className="md:hidden"
          aria-label={t('mail.mobileBackToList')}
          onClick={onCloseMobile}
        >
          <ArrowLeft className="size-4" aria-hidden="true" />
        </Button>
        {message ? (
          <>
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="ghost"
                  size="icon"
                  aria-label={t('reader.reply')}
                  onClick={() => reply('reply')}
                >
                  <Reply className="size-4" aria-hidden="true" />
                </Button>
              </TooltipTrigger>
              <TooltipContent>{t('reader.reply')}</TooltipContent>
            </Tooltip>
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="ghost"
                  size="icon"
                  aria-label={t('reader.forward')}
                  onClick={() => reply('forward')}
                >
                  <ForwardIcon />
                </Button>
              </TooltipTrigger>
              <TooltipContent>{t('reader.forward')}</TooltipContent>
            </Tooltip>
            {canModify ? (
              <Tooltip>
                <TooltipTrigger asChild>
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label={message.marked ? t('reader.unmark') : t('reader.mark')}
                    aria-pressed={message.marked}
                    onClick={() => message.preserved ? setDeleteOpen(true) : update.mutate({ marked: !message.marked })}
                  >
                    <Star
                      className={message.marked ? 'size-4 fill-current' : 'size-4'}
                      aria-hidden="true"
                    />
                  </Button>
                </TooltipTrigger>
                <TooltipContent>
                  {message.marked ? t('reader.unmark') : t('reader.mark')}
                </TooltipContent>
              </Tooltip>
            ) : null}
          </>
        ) : null}

        <div className="flex-1" />

        {message ? (
          <>
            <Tooltip>
              <TooltipTrigger asChild>
                <Button variant="ghost" size="icon" asChild>
                  <a href={messageRawUrl(message.id)} aria-label={t('reader.downloadOriginal')}>
                    <Download className="size-4" aria-hidden="true" />
                  </a>
                </Button>
              </TooltipTrigger>
              <TooltipContent>{t('reader.downloadOriginal')}</TooltipContent>
            </Tooltip>

            {canModify ? (
              <>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={t('reader.archive')}
                      onClick={() => archive.mutate()}
                      disabled={archive.isPending}
                    >
                      <Archive className="size-4" aria-hidden="true" />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>{t('reader.archive')}</TooltipContent>
                </Tooltip>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label={t('reader.delete')}
                      onClick={() => setDeleteOpen(true)}
                    >
                      <Trash2 className="size-4" aria-hidden="true" />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>{t('reader.delete')}</TooltipContent>
                </Tooltip>
              </>
            ) : null}
          </>
        ) : null}
      </div>

      {conversationMessages ? (
        <ScrollArea
          containerClassName="flex min-h-0 flex-1 flex-col"
          className="px-3 py-3 md:px-4"
        >
          <h1 className="px-1 pb-3 text-base font-semibold leading-snug md:text-lg">
            {conversationMessages[0].subject}
          </h1>
          <div className="space-y-2 pb-4">
            {conversationMessages.map((summary) => {
              if (summary.id !== expandedId) {
                return (
                  <ConversationRow
                    key={summary.id}
                    summary={summary}
                    onOpen={() => openMessage(summary.id)}
                  />
                );
              }
              if (!message) {
                return (
                  <div key={summary.id} className="rounded-xl border bg-card p-4">
                    <LoadingState label={t('reader.loading')} />
                  </div>
                );
              }
              return (
                <div key={summary.id} className="rounded-xl border bg-card">
                  <div className="px-3 pt-3 md:px-4">
                    <MessageHeader
                      message={message}
                      detailsOpen={detailsOpen}
                      onToggleDetails={() => setDetailsOpen((open) => !open)}
                    />
                    <MessageAttachments messageId={message.id} attachments={attachments} />
                  </div>
                  {remoteBar}
                  <div className="border-t p-2 md:p-3">
                    {bodyPane('h-[26rem] max-h-[60vh] min-h-[16rem]')}
                  </div>
                </div>
              );
            })}
          </div>
        </ScrollArea>
      ) : (
        <>
          <ScrollArea
            containerClassName="flex max-h-[46%] shrink-0 flex-col"
            className="border-b px-4 py-4 md:px-6"
          >
            <h1 className="text-base font-semibold leading-snug md:text-lg">{message?.subject}</h1>
            <div className="mt-3">
              {message ? (
                <MessageHeader
                  message={message}
                  detailsOpen={detailsOpen}
                  onToggleDetails={() => setDetailsOpen((open) => !open)}
                />
              ) : null}
            </div>
            {message ? <MessageAttachments messageId={message.id} attachments={attachments} /> : null}
          </ScrollArea>

          {remoteBar}

          {bodyPane('min-h-0 flex-1 p-3 pt-2 md:p-4 md:pt-2')}
        </>
      )}

      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={message?.preserved || inTrash ? t('reader.deletePermanentTitle') : t('reader.delete')}
        description={message?.preserved ? t('reader.deletePreserved') : inTrash ? t('reader.deletePermanentConfirm') : t('reader.deleteConfirm')}
        confirmLabel={t('common.delete')}
        pending={remove.isPending}
        onConfirm={() => remove.mutate()}
      />
    </motion.div>
  );
}

function ForwardIcon() {
  return <Send className="size-4" aria-hidden="true" />;
}
