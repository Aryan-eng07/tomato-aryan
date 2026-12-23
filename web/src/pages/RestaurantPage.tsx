import React, { useCallback, useEffect, useState } from 'react';
import { ClipboardList, Plus, RefreshCw, Trash2, UtensilsCrossed } from 'lucide-react';
import { ordersApi, restaurantsApi } from '@/lib/api';
import { useAuth } from '@/lib/auth';
import { getCookieJSON, setCookieJSON } from '@/lib/cookies';
import { StatusBadge } from '@/components/StatusBadge';
import { useToast } from '@/components/Toast';
import { MenuItemDTO, OrderDTO, RestaurantSummaryDTO } from '@/lib/types';

export const RestaurantPage: React.FC = () => {
  const { session } = useAuth();
  const { push, pushError } = useToast();

  const restPrefs = getCookieJSON<{ tab?: 'queue' | 'menu'; statusFilter?: string; autoRefresh?: boolean }>('tomato_rest_prefs', {});
  const [tab, setTab] = useState<'queue' | 'menu'>(restPrefs.tab || 'queue');
  const [orders, setOrders] = useState<OrderDTO[]>([]);
  const [menuItems, setMenuItems] = useState<MenuItemDTO[]>([]);
  const [summary, setSummary] = useState<RestaurantSummaryDTO | null>(null);
  const [statusFilter, setStatusFilter] = useState(restPrefs.statusFilter || '');
  const [loading, setLoading] = useState(false);
  const [loadingMenu, setLoadingMenu] = useState(false);
  const [autoRefresh, setAutoRefresh] = useState(restPrefs.autoRefresh ?? true);
  const [busyId, setBusyId] = useState<string | null>(null);

  useEffect(() => {
    setCookieJSON('tomato_rest_prefs', { tab, statusFilter, autoRefresh });
  }, [tab, statusFilter, autoRefresh]);

  // Add menu item form
  const [itemName, setItemName] = useState('');
  const [itemPrice, setItemPrice] = useState('');
  const [creatingItem, setCreatingItem] = useState(false);
  const [deletingItemId, setDeletingItemId] = useState<string | null>(null);

  const token = session?.token || null;
  const restaurantId = session?.role === 'RESTAURANT' ? session.id : null;

  const fetchQueue = useCallback(async () => {
    if (!token || !restaurantId) return;
    setLoading(true);
    try {
      const [list, sum] = await Promise.all([
        ordersApi.listRestaurantOrders(token, restaurantId, statusFilter || undefined, 50),
        restaurantsApi.summary(token, restaurantId).catch(() => null),
      ]);
      setOrders(list);
      if (sum) setSummary(sum);
    } catch (err) {
      pushError(err);
    } finally {
      setLoading(false);
    }
  }, [token, restaurantId, statusFilter, pushError]);

  const fetchMenu = useCallback(async () => {
    if (!restaurantId) return;
    setLoadingMenu(true);
    try {
      const list = await restaurantsApi.menu(restaurantId);
      setMenuItems(list);
    } catch (err) {
      pushError(err);
    } finally {
      setLoadingMenu(false);
    }
  }, [restaurantId, pushError]);

  useEffect(() => {
    fetchQueue();
    fetchMenu();
  }, [fetchQueue, fetchMenu]);

  useEffect(() => {
    if (!autoRefresh || !token || !restaurantId || tab !== 'queue') return;
    const id = setInterval(fetchQueue, 5000);
    return () => clearInterval(id);
  }, [autoRefresh, token, restaurantId, tab, fetchQueue]);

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

  const handleCreateMenuItem = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token || !restaurantId) return;
    const name = itemName.trim();
    const price = Number(itemPrice);
    if (!name || !Number.isFinite(price) || price <= 0) {
      push({ title: 'INVALID INPUT', message: 'Enter a valid item name and positive price.', variant: 'error' });
      return;
    }
    setCreatingItem(true);
    try {
      const created = await restaurantsApi.createMenuItem(token, restaurantId, { name, price, available: true });
      setMenuItems((prev) => [...prev, created]);
      setItemName('');
      setItemPrice('');
      push({
        title: 'ITEM ADDED',
        message: `${created.name} — ₹${created.price.toFixed(2)}`,
        variant: 'highlight',
      });
    } catch (err) {
      pushError(err);
    } finally {
      setCreatingItem(false);
    }
  };

  const handleDeleteMenuItem = async (itemId: string) => {
    if (!token || !restaurantId) return;
    setDeletingItemId(itemId);
    try {
      await restaurantsApi.deleteMenuItem(token, restaurantId, itemId);
      setMenuItems((prev) => prev.filter((it) => it.id !== itemId));
      push({ title: 'ITEM DELETED', message: itemId.slice(0, 8), variant: 'default' });
    } catch (err) {
      pushError(err);
    } finally {
      setDeletingItemId(null);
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
          <h1 className="text-xl font-bold tracking-tight">Restaurant Console</h1>
          <p className="text-xs text-[#646363] mt-1 font-mono">
            {session.display_name} · ID: <span className="text-[#dfdfdf]">{session.id}</span>
          </p>
        </div>
        <div className="flex items-center gap-2 flex-wrap">
          <div className="flex p-0.5 rounded-lg border border-[#646363]/40 bg-[#0c0c0c]">
            <button
              onClick={() => setTab('queue')}
              className={`px-3 py-1.5 rounded-md text-xs font-medium cursor-pointer flex items-center gap-1.5 transition-colors ${
                tab === 'queue' ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold' : 'text-[#646363] hover:text-[#dfdfdf]'
              }`}
            >
              <ClipboardList className="w-3.5 h-3.5" />
              Queue ({orders.length})
            </button>
            <button
              onClick={() => setTab('menu')}
              className={`px-3 py-1.5 rounded-md text-xs font-medium cursor-pointer flex items-center gap-1.5 transition-colors ${
                tab === 'menu' ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold' : 'text-[#646363] hover:text-[#dfdfdf]'
              }`}
            >
              <UtensilsCrossed className="w-3.5 h-3.5" />
              Menu ({menuItems.length})
            </button>
          </div>
          {tab === 'queue' ? (
            <>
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
            </>
          ) : (
            <button onClick={fetchMenu} disabled={loadingMenu} className="mono-btn-secondary">
              <RefreshCw className={`w-3.5 h-3.5 ${loadingMenu ? 'animate-spin' : ''}`} />
              Refresh
            </button>
          )}
        </div>
      </div>

      {/* Summary KPI Strip */}
      {summary && (
        <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-3">
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Total Orders</div>
            <div className="text-xl font-mono font-bold">{summary.total_orders}</div>
            <div className="text-[10px] font-mono text-[#646363]">{summary.orders_24h} in 24h</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Active</div>
            <div className="text-xl font-mono font-bold">{summary.active_orders}</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Delivered</div>
            <div className="text-xl font-mono font-bold">{summary.delivered_orders}</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Returns / Cancelled</div>
            <div className="text-xl font-mono font-bold">{summary.cancelled_orders}</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Revenue (24h)</div>
            <div className="text-xl font-mono font-bold">₹{summary.revenue_24h.toFixed(0)}</div>
          </div>
          <div className="rounded-xl border border-[#dfdfdf] bg-[#dfdfdf] text-[#0c0c0c] p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase opacity-70">Total Revenue</div>
            <div className="text-xl font-mono font-bold">₹{summary.total_revenue.toFixed(0)}</div>
            <div className="text-[10px] font-mono opacity-70">₹{summary.delivered_revenue.toFixed(0)} delivered</div>
          </div>
        </div>
      )}

      {/* KITCHEN QUEUE TAB */}
      {tab === 'queue' && (
        <>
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
        </>
      )}

      {/* MENU MANAGEMENT TAB */}
      {tab === 'menu' && (
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
          {/* Add Item Form */}
          <form onSubmit={handleCreateMenuItem} className="lg:col-span-4 mono-card p-5 space-y-4 h-fit">
            <div className="flex items-center gap-2 border-b border-[#646363]/30 pb-3">
              <Plus className="w-4 h-4 text-[#dfdfdf]" />
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Add Kitchen Item</h2>
            </div>

            <div>
              <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">
                Item Name
              </label>
              <input
                className="mono-input text-xs"
                required
                maxLength={160}
                value={itemName}
                onChange={(e) => setItemName(e.target.value)}
                placeholder="Masala Dosa"
              />
            </div>

            <div>
              <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">
                Price (₹)
              </label>
              <input
                className="mono-input font-mono text-xs"
                type="number"
                required
                min="0.01"
                step="0.01"
                value={itemPrice}
                onChange={(e) => setItemPrice(e.target.value)}
                placeholder="120.00"
              />
            </div>

            <button type="submit" disabled={creatingItem} className="mono-btn-primary w-full py-2">
              <Plus className="w-3.5 h-3.5" />
              {creatingItem ? 'Adding...' : 'Add to Menu'}
            </button>
            <p className="text-[10px] font-mono text-[#646363]">
              POST /api/restaurants/{session.id.slice(0, 8)}…/menu
            </p>
          </form>

          {/* Menu Items List */}
          <div className="lg:col-span-8 mono-card p-5 space-y-4">
            <div className="flex items-center justify-between border-b border-[#646363]/30 pb-3">
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Current Menu</h2>
              <span className="text-[11px] font-mono text-[#646363]">{menuItems.length} item(s)</span>
            </div>

            {loadingMenu && menuItems.length === 0 ? (
              <div className="text-xs text-[#646363] py-8 text-center">Loading menu…</div>
            ) : menuItems.length === 0 ? (
              <div className="text-xs text-[#646363] py-8 text-center border border-dashed border-[#646363]/40 rounded-lg">
                No menu items yet. Add your first dish using the form on the left.
              </div>
            ) : (
              <div className="space-y-2">
                {menuItems.map((it) => (
                  <div
                    key={it.id}
                    className="rounded-lg border border-[#646363]/40 px-4 py-3 flex items-center justify-between gap-3"
                  >
                    <div className="min-w-0">
                      <div className="text-sm font-semibold truncate">{it.name}</div>
                      <div className="text-[10px] font-mono text-[#646363] mt-0.5">{it.id}</div>
                    </div>
                    <div className="flex items-center gap-3 shrink-0">
                      <span className="font-mono text-sm font-bold">₹{it.price.toFixed(2)}</span>
                      <button
                        type="button"
                        disabled={deletingItemId === it.id}
                        onClick={() => handleDeleteMenuItem(it.id)}
                        className="mono-btn-secondary p-1.5"
                        title="Delete item"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
};
