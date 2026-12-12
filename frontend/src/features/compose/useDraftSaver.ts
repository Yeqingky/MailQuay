import { useCallback, useEffect, useLayoutEffect, useRef } from 'react';
import type { Draft, DraftInput } from './draft-api';
import { createDraft, updateDraft } from './draft-api';

export interface DraftSaverOptions {
  enabled: boolean;
  draftId: string | undefined;
  revision: number;
  getPayload: () => DraftInput | null;
  onSaved: (draft: Draft, payload: DraftInput) => void;
  onError: (error: unknown) => void;
  onSavingChange: (saving: boolean) => void;
}

export interface DraftSaver {
  schedule: () => void;
  flush: () => Promise<Draft | undefined>;
  cancel: () => void;
  pending: () => boolean;
  prime: (draft: Draft) => void;
}

const DEBOUNCE_MS = 2000;
const MAX_WAIT_MS = 10_000;

/**
 * Two timers implement the draft save policy: save 2s after typing stops,
 * or at most 10s after the first unsaved change.
 */
export function useDraftSaver({
  enabled,
  draftId,
  revision,
  getPayload,
  onSaved,
  onError,
  onSavingChange,
}: DraftSaverOptions): DraftSaver {
  const draftIdRef = useRef(draftId);
  const revisionRef = useRef(revision);
  const dirtyRef = useRef(false);
  const debounceRef = useRef<number | undefined>(undefined);
  const maxRef = useRef<number | undefined>(undefined);
  const payloadRef = useRef(getPayload);
  const callbacksRef = useRef({ onSaved, onError, onSavingChange });
  const inFlightRef = useRef<Promise<Draft | undefined> | null>(null);
  const enabledRef = useRef(enabled);
  const latestDraftRef = useRef<Draft | undefined>(undefined);

  useLayoutEffect(() => {
    payloadRef.current = getPayload;
    callbacksRef.current = { onSaved, onError, onSavingChange };
    enabledRef.current = enabled;
  });

  const clearTimers = useCallback(() => {
    if (debounceRef.current !== undefined) window.clearTimeout(debounceRef.current);
    if (maxRef.current !== undefined) window.clearTimeout(maxRef.current);
    debounceRef.current = undefined;
    maxRef.current = undefined;
  }, []);

  useEffect(() => clearTimers, [clearTimers]);

  const save = useCallback(async (): Promise<Draft | undefined> => {
    while (inFlightRef.current) await inFlightRef.current;
    if (!enabledRef.current || !dirtyRef.current) return latestDraftRef.current;
    const payload = payloadRef.current();
    if (!payload) return latestDraftRef.current;
    clearTimers();
    // Only acknowledge the snapshot being submitted. Edits made while the
    // request is in flight schedule a new save against its returned revision.
    dirtyRef.current = false;
    callbacksRef.current.onSavingChange(true);
    const request = draftIdRef.current
      ? updateDraft(draftIdRef.current, { ...payload, revision: revisionRef.current })
      : createDraft(payload);
    inFlightRef.current = request;
    try {
      const saved = await request;
      draftIdRef.current = saved.id;
      revisionRef.current = saved.revision;
      latestDraftRef.current = saved;
      callbacksRef.current.onSaved(saved, payload);
      return saved;
    } catch (error) {
      dirtyRef.current = true;
      callbacksRef.current.onError(error);
      throw error;
    } finally {
      inFlightRef.current = null;
      callbacksRef.current.onSavingChange(false);
    }
  }, [clearTimers]);

  const schedule = useCallback(() => {
    dirtyRef.current = true;
    if (debounceRef.current !== undefined) window.clearTimeout(debounceRef.current);
    debounceRef.current = window.setTimeout(() => {
      void save().catch(() => undefined);
    }, DEBOUNCE_MS);
    if (maxRef.current === undefined) {
      maxRef.current = window.setTimeout(() => {
        void save().catch(() => undefined);
      }, MAX_WAIT_MS);
    }
  }, [save]);

  const flush = useCallback(async (): Promise<Draft | undefined> => {
    clearTimers();
    while (inFlightRef.current || dirtyRef.current) {
      if (!enabledRef.current || !payloadRef.current()) break;
      await save();
    }
    return latestDraftRef.current;
  }, [clearTimers, save]);

  const cancel = useCallback(() => {
    clearTimers();
    dirtyRef.current = false;
  }, [clearTimers]);

  const pending = useCallback(() => dirtyRef.current || inFlightRef.current !== null, []);

  const prime = useCallback((draft: Draft) => {
    latestDraftRef.current = draft;
    draftIdRef.current = draft.id;
    revisionRef.current = draft.revision;
  }, []);

  return { schedule, flush, cancel, pending, prime };
}
