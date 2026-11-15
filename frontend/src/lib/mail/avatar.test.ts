import { describe, expect, it } from 'vitest';
import { avatarUrl } from './avatar';

describe('avatar URL', () => {
  it('builds a backend avatar URL', () => {
    expect(avatarUrl(' notifications@github.com ', 96)).toBe(
      '/api/v1/avatars?email=notifications%40github.com&size=96',
    );
  });

  it('uses the default size', () => {
    expect(avatarUrl('user@example.com')).toContain('size=80');
  });

  it('does not request an avatar for an empty email', () => {
    expect(avatarUrl('')).toBeNull();
  });
});
