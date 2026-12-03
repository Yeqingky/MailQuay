import { useTranslation } from 'react-i18next';
import { CircleAlert, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { toast } from '@/components/ui/toast';
import { useDesktopNotifications } from '@/hooks/useDesktopNotifications';
import { useUiStore } from '@/stores/ui';

export function NotificationPrompt() {
  const { t } = useTranslation();
  const requested = useUiStore((state) => state.notificationPromptRequested);
  const ignored = useUiStore((state) => state.notificationPromptIgnored);
  const dismiss = useUiStore((state) => state.dismissNotificationPrompt);
  const ignore = useUiStore((state) => state.ignoreNotificationPrompt);
  const { supported, permission, request } = useDesktopNotifications();

  if (!requested || !supported || ignored || permission === 'granted') {
    return null;
  }

  const enable = async () => {
    dismiss();
    if (await request()) {
      toast(t('notifications.enabled'), { variant: 'success' });
    }
  };

  return (
    <div
      role="region"
      aria-label={t('notifications.prompt')}
      aria-live="polite"
      className="fixed bottom-[calc(1.5rem+env(safe-area-inset-bottom))] right-4 z-[70] w-[min(20rem,calc(100vw-2rem))] rounded-xl border bg-popover p-3 text-popover-foreground shadow-lg"
    >
      <div className="flex items-start gap-2.5">
        <CircleAlert
          className="mt-0.5 size-5 shrink-0 text-amber-600 dark:text-amber-400"
          aria-hidden="true"
        />
        <div className="min-w-0 flex-1">
          <p className="text-[13px] font-medium leading-5">{t('notifications.warning')}</p>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          aria-label={t('common.close')}
          className="-mr-1 -mt-1 text-muted-foreground hover:bg-accent hover:text-accent-foreground"
          onClick={dismiss}
        >
          <X aria-hidden="true" />
        </Button>
      </div>
      <div className="mt-2 flex justify-start gap-2">
        {permission === 'default' ? (
          <Button type="button" size="sm" onClick={() => void enable()}>
            {t('notifications.enable')}
          </Button>
        ) : null}
        <Button type="button" size="sm" variant="ghost" onClick={ignore}>
          {t('notifications.ignore')}
        </Button>
      </div>
    </div>
  );
}
