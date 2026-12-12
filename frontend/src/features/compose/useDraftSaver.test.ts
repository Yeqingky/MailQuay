import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { createDraft, updateDraft, type Draft } from './draft-api';
import { useDraftSaver } from './useDraftSaver';

vi.mock('./draft-api', () => ({ createDraft: vi.fn(), updateDraft: vi.fn() }));

afterEach(() => {
  vi.useRealTimers();
  vi.resetAllMocks();
});

it('flushes typing during the first autosave against the returned revision', async () => {
  vi.useFakeTimers();
  const first = Promise.withResolvers<Draft>();
  vi.mocked(createDraft).mockReturnValue(first.promise);
  vi.mocked(updateDraft).mockResolvedValue({ id: 'draft', revision: 2 } as Draft);
  let text = 'first';
  const { result } = renderHook(() => useDraftSaver({
    enabled: true, draftId: undefined, revision: 0,
    getPayload: () => ({ accountId: 'a', subject: text, bodyHtml: text, bodyText: text }),
    onSaved: vi.fn(), onError: vi.fn(), onSavingChange: vi.fn(),
  }));
  result.current.schedule();
  await act(() => vi.advanceTimersByTimeAsync(2000));
  text = 'latest';
  result.current.schedule();
  const sending = result.current.flush();
  first.resolve({ id: 'draft', revision: 1 } as Draft);
  expect((await sending)?.revision).toBe(2);
  expect(updateDraft).toHaveBeenCalledWith('draft', expect.objectContaining({revision: 1, bodyText: 'latest'}));
  expect(createDraft).toHaveBeenCalledTimes(1);
});
