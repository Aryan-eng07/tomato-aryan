import React, { createContext, useCallback, useContext, useEffect, useMemo, useState } from 'react';
import { AuthSession, SavedRestaurant, UserRole } from './types';
import { deleteCookie, getCookieJSON, setCookieJSON } from './cookies';
import { authApi } from './api';

const ACTIVE_KEY = 'tomato_active_session';
const SAVED_SESSIONS_KEY = 'tomato_saved_sessions';
const SAVED_RESTAURANTS_KEY = 'tomato_saved_restaurants';

interface AuthContextValue {
  session: AuthSession | null;
  savedSessions: AuthSession[];
  savedRestaurants: SavedRestaurant[];
  setSession: (s: AuthSession, remember?: boolean) => void;
  addSavedSession: (s: AuthSession) => void;
  switchSession: (id: string) => void;
  removeSavedSession: (id: string) => void;
  logout: () => Promise<void>;
  addSavedRestaurant: (r: SavedRestaurant) => void;
  removeSavedRestaurant: (id: string) => void;
}

const AuthContext = createContext<AuthContextValue | null>(null);

function loadJSON<T>(key: string, fallback: T): T {
  try {
    const raw = localStorage.getItem(key);
    return raw ? (JSON.parse(raw) as T) : fallback;
  } catch {
    return fallback;
  }
}

export function roleHomePath(role?: UserRole): string {
  switch (role) {
    case 'CUSTOMER':
      return '/customer';
    case 'RESTAURANT':
      return '/restaurant';
    case 'RIDER':
      return '/rider';
    case 'ADMIN':
      return '/admin';
    default:
      return '/auth';
  }
}

export const AuthProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const [session, setSessionState] = useState<AuthSession | null>(() => {
    const fromCookie = getCookieJSON<AuthSession | null>(ACTIVE_KEY, null);
    if (fromCookie) return fromCookie;
    return loadJSON<AuthSession | null>(ACTIVE_KEY, null);
  });
  const [savedSessions, setSavedSessions] = useState<AuthSession[]>(() => loadJSON<AuthSession[]>(SAVED_SESSIONS_KEY, []));
  const [savedRestaurants, setSavedRestaurants] = useState<SavedRestaurant[]>(() =>
    loadJSON<SavedRestaurant[]>(SAVED_RESTAURANTS_KEY, [])
  );

  useEffect(() => {
    if (session) {
      setCookieJSON(ACTIVE_KEY, session);
      localStorage.setItem(ACTIVE_KEY, JSON.stringify(session));
    } else {
      deleteCookie(ACTIVE_KEY);
      localStorage.removeItem(ACTIVE_KEY);
    }
  }, [session]);

  useEffect(() => {
    localStorage.setItem(SAVED_SESSIONS_KEY, JSON.stringify(savedSessions));
  }, [savedSessions]);

  useEffect(() => {
    localStorage.setItem(SAVED_RESTAURANTS_KEY, JSON.stringify(savedRestaurants));
  }, [savedRestaurants]);

  useEffect(() => {
    const updateRefreshedToken = (event: Event) => {
      const detail = (event as CustomEvent<{ id: string; token: string }>).detail;
      if (!detail) return;
      setSessionState((current) => (current?.id === detail.id ? { ...current, token: detail.token } : current));
      setSavedSessions((current) =>
        current.map((saved) => (saved.id === detail.id ? { ...saved, token: detail.token } : saved))
      );
    };
    window.addEventListener('tomato:access-token-refreshed', updateRefreshedToken);
    return () => window.removeEventListener('tomato:access-token-refreshed', updateRefreshedToken);
  }, []);

  const addSavedSession = useCallback((s: AuthSession) => {
    const entry: AuthSession = { ...s, savedAt: new Date().toISOString() };
    setSavedSessions((prev) => {
      const filtered = prev.filter((item) => item.id !== s.id);
      return [entry, ...filtered].slice(0, 12);
    });
  }, []);

  const setSession = useCallback(
    (s: AuthSession, remember = true) => {
      const entry: AuthSession = { ...s, savedAt: new Date().toISOString() };
      setSessionState(entry);
      if (remember) {
        addSavedSession(entry);
      }
    },
    [addSavedSession]
  );

  const switchSession = useCallback(
    (id: string) => {
      const found = savedSessions.find((item) => item.id === id);
      if (found) setSessionState(found);
    },
    [savedSessions]
  );

  const removeSavedSession = useCallback((id: string) => {
    setSavedSessions((prev) => prev.filter((item) => item.id !== id));
    setSessionState((curr) => (curr?.id === id ? null : curr));
  }, []);

  const logout = useCallback(async () => {
    setSessionState(null);
    await authApi.logout();
  }, []);

  const addSavedRestaurant = useCallback((r: SavedRestaurant) => {
    setSavedRestaurants((prev) => {
      const filtered = prev.filter((item) => item.id !== r.id);
      return [r, ...filtered].slice(0, 20);
    });
  }, []);

  const removeSavedRestaurant = useCallback((id: string) => {
    setSavedRestaurants((prev) => prev.filter((item) => item.id !== id));
  }, []);

  const value = useMemo(
    () => ({
      session,
      savedSessions,
      savedRestaurants,
      setSession,
      addSavedSession,
      switchSession,
      removeSavedSession,
      logout,
      addSavedRestaurant,
      removeSavedRestaurant,
    }),
    [
      session,
      savedSessions,
      savedRestaurants,
      setSession,
      addSavedSession,
      switchSession,
      removeSavedSession,
      logout,
      addSavedRestaurant,
      removeSavedRestaurant,
    ]
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
};

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext);
  if (!ctx) throw new Error('useAuth must be used inside AuthProvider');
  return ctx;
}
