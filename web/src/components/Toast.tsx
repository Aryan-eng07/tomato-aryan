import React, { createContext, useCallback, useContext, useState } from 'react';
import { X } from 'lucide-react';
import { APIError } from '@/lib/types';

interface ToastItem {
  id: string;
  title: string;
  message?: string;
  meta?: string;
  variant: 'default' | 'error' | 'highlight';
}

interface ToastContextValue {
  push: (item: Omit<ToastItem, 'id'>) => void;
  pushError: (err: unknown, fallback?: string) => void;
}

const ToastContext = createContext<ToastContextValue | null>(null);

export const ToastProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const [items, setItems] = useState<ToastItem[]>([]);

  const remove = useCallback((id: string) => {
    setItems((prev) => prev.filter((t) => t.id !== id));
  }, []);

  const push = useCallback(
    (item: Omit<ToastItem, 'id'>) => {
      const id = `${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      setItems((prev) => [...prev, { ...item, id }].slice(-5));
      setTimeout(() => remove(id), item.variant === 'error' ? 7000 : 4000);
    },
    [remove]
  );

  const pushError = useCallback(
    (err: unknown, fallback = 'Request failed') => {
      if (err instanceof APIError) {
        push({
          title: err.code,
          message: err.message,
          meta: err.requestId ? `req: ${err.requestId}` : `HTTP ${err.status}`,
          variant: 'error',
        });
        return;
      }
      push({
        title: 'ERROR',
        message: err instanceof Error ? err.message : fallback,
        variant: 'error',
      });
    },
    [push]
  );

  return (
    <ToastContext.Provider value={{ push, pushError }}>
      {children}
      <div className="fixed bottom-4 right-4 z-[9999] flex flex-col gap-2 max-w-sm w-full pointer-events-none px-4 sm:px-0">
        {items.map((t) => (
          <div
            key={t.id}
            className={`pointer-events-auto rounded-lg border px-3.5 py-2.5 flex items-start gap-3 transition-all ${
              t.variant === 'highlight'
                ? 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf]'
                : t.variant === 'error'
                ? 'bg-[#0c0c0c] text-[#dfdfdf] border-[#dfdfdf]'
                : 'bg-[#0c0c0c] text-[#dfdfdf] border-[#646363]'
            }`}
          >
            <div className="flex-1 min-w-0">
              <div className="text-[11px] font-semibold tracking-wider uppercase">{t.title}</div>
              {t.message && (
                <div
                  className={`text-xs mt-0.5 break-words ${
                    t.variant === 'highlight' ? 'text-[#0c0c0c]/85' : 'text-[#dfdfdf]/85'
                  }`}
                >
                  {t.message}
                </div>
              )}
              {t.meta && (
                <div
                  className={`text-[10px] mt-1 font-mono ${
                    t.variant === 'highlight' ? 'text-[#0c0c0c]/60' : 'text-[#646363]'
                  }`}
                >
                  {t.meta}
                </div>
              )}
            </div>
            <button
              onClick={() => remove(t.id)}
              className={`shrink-0 opacity-60 hover:opacity-100 cursor-pointer ${
                t.variant === 'highlight' ? 'text-[#0c0c0c]' : 'text-[#dfdfdf]'
              }`}
              aria-label="Dismiss"
            >
              <X className="w-3.5 h-3.5" />
            </button>
          </div>
        ))}
      </div>
    </ToastContext.Provider>
  );
};

export function useToast(): ToastContextValue {
  const ctx = useContext(ToastContext);
  if (!ctx) throw new Error('useToast must be used inside ToastProvider');
  return ctx;
}
