import { apiUrl } from '@/lib/api/client';

export function avatarUrl(email: string, size = 80): string | null {
  const value = email.trim();
  if (!value) return null;

  const params = new URLSearchParams({
    email: value,
    size: String(size),
  });
  return apiUrl(`/avatars?${params.toString()}`);
}
