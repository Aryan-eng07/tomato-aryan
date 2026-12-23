import { useEffect, useRef, useState } from 'react';
import { apiUrl } from './api';

export type StreamState = 'idle' | 'connecting' | 'live' | 'reconnecting' | 'closed' | 'error';

export function useSSEStream(
  path: string | null,
  token: string | null,
  handlers: Record<string, (data: unknown, event: MessageEvent) => void>
): StreamState {
  const [state, setState] = useState<StreamState>('idle');
  const handlersRef = useRef(handlers);
  handlersRef.current = handlers;

  useEffect(() => {
    if (!path || !token) {
      setState('idle');
      return;
    }

    setState('connecting');
    const sep = path.includes('?') ? '&' : '?';
    const url = apiUrl(`${path}${sep}token=${encodeURIComponent(token)}`);
    const es = new EventSource(url);

    let closedByEnd = false;

    es.onopen = () => {
      setState('live');
    };

    const eventNames = Object.keys(handlersRef.current);
    for (const name of eventNames) {
      es.addEventListener(name, (ev) => {
        const msg = ev as MessageEvent;
        let parsed: unknown = msg.data;
        try {
          parsed = JSON.parse(msg.data);
        } catch {
          // keep raw string
        }
        handlersRef.current[name]?.(parsed, msg);
        if (name === 'end') {
          closedByEnd = true;
          setState('closed');
          es.close();
        }
      });
    }

    es.onerror = () => {
      if (closedByEnd) return;
      if (es.readyState === EventSource.CLOSED) {
        setState('error');
      } else {
        setState('reconnecting');
      }
    };

    return () => {
      closedByEnd = true;
      es.close();
    };
  }, [path, token]);

  return state;
}
