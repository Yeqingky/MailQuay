export type ComposeChannelMessage =
  | { type: 'query'; draftId: string }
  | { type: 'open'; draftId: string }
  | { type: 'draft-saved'; draftId: string; revision: number }
  | { type: 'draft-sent'; draftId: string };

export function parseComposeChannelMessage(value: unknown): ComposeChannelMessage | null {
  if (typeof value !== 'object' || value === null) return null;
  if (!('type' in value) || typeof value.type !== 'string') return null;
  if (!('draftId' in value) || typeof value.draftId !== 'string') return null;
  const draftId = value.draftId;
  if (value.type === 'query' || value.type === 'open' || value.type === 'draft-sent') {
    return { type: value.type, draftId };
  }
  if (value.type === 'draft-saved') {
    if (!('revision' in value) || typeof value.revision !== 'number') return null;
    return {
      type: 'draft-saved',
      draftId,
      revision: value.revision,
    };
  }
  return null;
}
