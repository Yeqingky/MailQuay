import { useCallback } from 'react';
import { useQuery } from '@tanstack/react-query';
import { fetchSettings, settingsKeys } from '@/features/settings/api';
import { useComposeStore, type ComposeSeed } from '@/stores/compose';

export const COMPOSE_CHANNEL = 'mailquay-compose';
export const WINDOW_NAME_PREFIX = 'mailquay-compose:';
export const SEED_STORAGE_KEY = 'mailquay:compose-seed';
const WINDOW_FEATURES = 'popup=yes,width=1040,height=780';

export function draftWindowName(draftId: string): string {
  return `${WINDOW_NAME_PREFIX}${draftId}`;
}

export function parseDraftWindowName(name: string): string | undefined {
  return name.startsWith(WINDOW_NAME_PREFIX) ? name.slice(WINDOW_NAME_PREFIX.length) : undefined;
}

function existingComposeWindowIsOpen(handle: Window): boolean {
  try {
    return handle.location.pathname === '/compose';
  } catch {
    return false;
  }
}

export function useComposeLauncher() {
  const openCompose = useComposeStore((state) => state.openCompose);
  const settings = useQuery({ queryKey: settingsKeys.detail, queryFn: fetchSettings });

  const launch = useCallback(
    (seed: ComposeSeed = { mode: 'new' }) => {
      const composeWindowMode = settings.data?.composeWindowMode ?? 'new_window';
      if (composeWindowMode === 'in_app') {
        openCompose(seed);
        return;
      }

      if (seed.draftId) {
        // Opening with an empty URL focuses an existing named window without
        // navigating it, so unsaved content in that window is preserved.
        const opened = window.open('', draftWindowName(seed.draftId), WINDOW_FEATURES);
        if (!opened) {
          openCompose(seed);
          return;
        }
        if (existingComposeWindowIsOpen(opened)) {
          opened.focus();
          return;
        }
        opened.location.assign('/compose');
        opened.focus();
        return;
      }

      // Start synchronously in the click handler. The new window owns its
      // session storage and creates a draft only after the first edit.
      const opened = window.open('', '_blank', WINDOW_FEATURES);
      if (!opened) {
        openCompose(seed);
        return;
      }
      try {
        opened.sessionStorage.setItem(SEED_STORAGE_KEY, JSON.stringify(seed));
        opened.location.assign('/compose');
        opened.focus();
      } catch {
        opened.close();
        openCompose(seed);
      }
    },
    [openCompose, settings.data?.composeWindowMode],
  );

  return { launch };
}
