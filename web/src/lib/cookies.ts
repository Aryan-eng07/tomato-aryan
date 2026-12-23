const DEFAULT_MAX_AGE = 60 * 60 * 24 * 30; // 30 days

export function getCookie(name: string): string | null {
  if (typeof document === 'undefined') return null;
  const prefix = `${encodeURIComponent(name)}=`;
  const parts = document.cookie.split(';');
  for (const part of parts) {
    const trimmed = part.trim();
    if (trimmed.startsWith(prefix)) {
      return decodeURIComponent(trimmed.slice(prefix.length));
    }
  }
  return null;
}

export function setCookie(name: string, value: string, maxAgeSeconds = DEFAULT_MAX_AGE): void {
  if (typeof document === 'undefined') return;
  const encoded = encodeURIComponent(value);
  // Respect browser ~4KB per-cookie limit
  if (encoded.length > 3800) return;
  document.cookie = `${encodeURIComponent(name)}=${encoded}; path=/; max-age=${maxAgeSeconds}; SameSite=Lax`;
}

export function deleteCookie(name: string): void {
  if (typeof document === 'undefined') return;
  document.cookie = `${encodeURIComponent(name)}=; path=/; max-age=0; SameSite=Lax`;
}

export function getCookieJSON<T>(name: string, fallback: T): T {
  const raw = getCookie(name);
  if (!raw) return fallback;
  try {
    return JSON.parse(raw) as T;
  } catch {
    return fallback;
  }
}

export function setCookieJSON(name: string, value: unknown, maxAgeSeconds = DEFAULT_MAX_AGE): void {
  try {
    setCookie(name, JSON.stringify(value), maxAgeSeconds);
  } catch {
    // ignore serialization error
  }
}
