import React, { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { ordersApi } from '@/lib/api';
import { useAuth } from '@/lib/auth';
import { StatusBadge } from '@/components/StatusBadge';
import { useToast } from '@/components/Toast';
import { OrderDTO } from '@/lib/types';

export const RestaurantPage: React.FC = () => {
  const { session } = useAuth();
  const { push, pushError } = useToast();

  const [orders, setOrders] = useState<OrderDTO[]>([]);
  const [statusFilter, setStatusFilter] = useState('');
  const [loading, setLoading] = useState(false);
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [busyId, setBusyId] = useState<string | null>(null);

  const token = session?.token || null;
  const restaurantId = session?.role === 'RESTAURANT' ? session.id : null;

  const fetchQueue = useCallback(async () => {
    if (!token || !restaurantId) return;
    setLoading(true);
    try {
      const list = await ordersApi.listRestaurantOrders(token, restaurantId, statusFilter || undefined, 50);
      setOrders(list);
    } catch (err) {
      pushError(err);
    } finally {
      setLoading(false);
    }
  }, [token, restaurantId, statusFilter, pushError]);

  useEffect(() => {
    fetchQueue();
  }, [fetchQueue]);

  useEffect(() => {
    if (!autoRefresh || !token || !restaurantId) return;
    const id = setInterval(fetchQueue, 5000);
    return () => clearInterval(id);
  }, [autoRefresh, token, restaurantId, fetchQueue]);

  const handleTransition = async (orderId: string, status: string) => {
    if (!token) return;
    setBusyId(orderId);
    try {
      await ordersApi.updateStatus(token, orderId, status);
      push({ title: `ORDER ${status}`, message: orderId.slice(0, 8), variant: 'highlight' });
      await fetchQueue();
    } catch (err) {
      pushError(err);
    } finally {
      setBusyId(null);
    }
  };

  if (!session || session.role !== 'RESTAURANT') {
    return (
      <div className="mono-card p-8 text-center space-y-3">
        <div className="text-sm font-mono uppercase tracking-wider">Restaurant Session Required</div>
        <p className="text-xs text-[#646363]">
          Sign in or switch to a <span className="text-[#dfdfdf]">RESTAURANT</span> account from the Accounts page.
        </p>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <div className="border-b border-[#646363]/40 pb-4 flex flex-col sm:flex-row sm:items-end justify-between gap-3">
        <div>
          <h1 className="text-xl font-bold tracking-tight">Kitchen Queue</h1>
          <p className="text-xs text-[#646363] mt-1 font-mono">
            {session.display_name} · ID: <span className="text-[#dfdfdf]">{session.id}</span>
          </p>
        </div>
        <div className="flex items-center gap-2">
          <label className="flex items-center gap-2 text-[11px] font-mono text-[#646363] cursor-pointer select-none px-2">
            <input
              type="checkbox"
              checked={autoRefresh}
              onChange={(e) => setAutoRefresh(e.target.checked)}
              className="accent-[#dfdfdf]"
            />
            AUTO 5s
          </label>
          <button onClick={fetchQueue} disabled={loading} className="mono-btn-secondary">
            <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
            Refresh
          </button>
        </div>
      </div>

      <div className="flex gap-1.5 flex-wrap">
        {['', 'PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED'].map((st) => (
          <button
            key={st || 'ALL'}
            onClick={() => setStatusFilter(st)}
            className={`px-2.5 py-1 rounded border text-[10px] font-mono uppercase cursor-pointer transition-colors ${
              statusFilter === st
                ? 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf] font-semibold'
                : 'text-[#646363] border-[#646363]/40 hover:text-[#dfdfdf]'
            }`}
          >
            {st || 'ALL'}
          </button>
        ))}
      </div>

      {orders.length === 0 ? (
        <div className="mono-card p-10 text-center text-xs text-[#646363]">No orders in this queue.</div>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {orders.map((o) => {
            const busy = busyId === o.id;
            return (
              <div key={o.id} className="mono-card p-4 flex flex-col justify-between gap-4">
                <div className="space-y-3">
                  <div className="flex items-start justify-between gap-2">
                    <div>
                      <div className="font-mono text-xs font-bold">{o.id.slice(0, 8)}…</div>
                      <div className="text-[10px] font-mono text-[#646363] mt-0.5">
                        {new Date(o.created_at).toLocaleTimeString()}
                      </div>
                    </div>
                    <StatusBadge value={o.status} />
                  </div>

                  <div className="flex items-center gap-1.5 flex-wrap">
                    <StatusBadge value={o.payment_status} />
                    <StatusBadge value={o.dispatch_status} />
                  </div>

                  <div className="border-t border-[#646363]/30 pt-2.5 space-y-1">
                    {o.items.map((it, idx) => (
                      <div key={idx} className="flex items-center justify-between text-xs">
                        <span className="truncate">
                          <span className="font-mono text-[#646363] mr-1.5">{it.quantity}×</span>
                          {it.name}
                        </span>
                        <span className="font-mono text-[#646363]">₹{(it.unit_price * it.quantity).toFixed(2)}</span>
                      </div>
                    ))}
                  </div>
                </div>

                <div className="flex items-center justify-between gap-2 border-t border-[#646363]/30 pt-3">
                  <span className="font-mono text-xs font-bold">₹{o.total.toFixed(2)}</span>
                  <div className="flex items-center gap-1.5">
                    {o.status === 'PLACED' && (
                      <button
                        disabled={busy}
                        onClick={() => handleTransition(o.id, 'ACCEPTED')}
                        className="mono-btn-primary py-1 px-2.5 text-[11px]"
                      >
                        Accept
                      </button>
                    )}
                    {o.status === 'ACCEPTED' && (
                      <button
                        disabled={busy}
                        onClick={() => handleTransition(o.id, 'READY')}
                        className="mono-btn-primary py-1 px-2.5 text-[11px]"
                      >
                        Mark Ready
                      </button>
                    )}
                    {o.status !== 'DELIVERED' && o.status !== 'CANCELLED' && (
                      <button
                        disabled={busy}
                        onClick={() => handleTransition(o.id, 'CANCELLED')}
                        className="mono-btn-secondary py-1 px-2.5 text-[11px]"
                      >
                        Cancel
                      </button>
                    )}
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
};
