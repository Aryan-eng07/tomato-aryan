import React, { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Bot,
  ChevronDown,
  ChevronUp,
  Clock,
  CreditCard,
  Minus,
  Plus,
  RefreshCw,
  Send,
  ShoppingBag,
  Store,
  Trash2,
  X,
} from 'lucide-react';
import { ordersApi, paymentsApi, restaurantsApi, supportApi } from '@/lib/api';
import { signWebhookPayload } from '@/lib/webhook';
import { useAuth } from '@/lib/auth';
import { getCookieJSON, setCookieJSON } from '@/lib/cookies';
import { useSSEStream } from '@/lib/sse';
import { MapMarker, MapView } from '@/components/MapView';
import { StatusBadge } from '@/components/StatusBadge';
import { useToast } from '@/components/Toast';
import { MenuItemDTO, OrderDTO, OrderStatus, RestaurantDTO, SupportAskResponse } from '@/lib/types';

const STATUS_STEPS: OrderStatus[] = ['PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED'];

function randomKey(): string {
  return `ord-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
}

export const CustomerPage: React.FC = () => {
  const { session, savedRestaurants, addSavedRestaurant } = useAuth();
  const { push, pushError } = useToast();

  const custPrefs = getCookieJSON<{ view?: 'browse' | 'orders'; statusFilter?: string; activeRestId?: string | null }>('tomato_cust_prefs', {});
  const [view, setView] = useState<'browse' | 'orders'>(custPrefs.view || 'browse');
  const [restaurants, setRestaurants] = useState<RestaurantDTO[]>([]);
  const [loadingRestaurants, setLoadingRestaurants] = useState(false);
  const [activeRestId, setActiveRestId] = useState<string | null>(custPrefs.activeRestId || null);
  const [menuItems, setMenuItems] = useState<MenuItemDTO[]>([]);
  const [loadingMenu, setLoadingMenu] = useState(false);

  const [cart, setCart] = useState<Record<string, { item: MenuItemDTO; qty: number }>>({});
  const [cartDropoff, setCartDropoff] = useState<{ lat: number; lng: number }>({ lat: 12.985, lng: 77.605 });
  const [placingCart, setPlacingCart] = useState(false);
  const [pricing, setPricing] = useState<{ rate_per_km: number; gst_rate: number }>({ rate_per_km: 10, gst_rate: 0.18 });

  useEffect(() => {
    restaurantsApi
      .pricing()
      .then((p) => {
        if (p && p.rate_per_km > 0) setPricing({ rate_per_km: p.rate_per_km, gst_rate: p.gst_rate ?? 0.18 });
      })
      .catch(() => {
        // Fallback to defaults (₹10/km + 18% GST)
      });
  }, []);

  // Orders & SSE state
  const [orders, setOrders] = useState<OrderDTO[]>([]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [selectedOrder, setSelectedOrder] = useState<OrderDTO | null>(null);
  const [loadingOrders, setLoadingOrders] = useState(false);
  const [statusFilter, setStatusFilter] = useState(custPrefs.statusFilter || '');

  useEffect(() => {
    setCookieJSON('tomato_cust_prefs', { view, statusFilter, activeRestId });
  }, [view, statusFilter, activeRestId]);

  const [riderPos, setRiderPos] = useState<{ lat: number; lng: number } | null>(null);
  const [trail, setTrail] = useState<Array<[number, number]>>([]);
  const [etaText, setEtaText] = useState<string | null>(null);
  const [eventLog, setEventLog] = useState<string[]>([]);
  const [showLog, setShowLog] = useState(false);

  // Custom UUID order modal
  const [createOpen, setCreateOpen] = useState(false);
  const [restId, setRestId] = useState(savedRestaurants[0]?.id || '');
  const [restName, setRestName] = useState('');
  const [dropoff, setDropoff] = useState<{ lat: number; lng: number }>({ lat: 12.985, lng: 77.605 });
  const [idemKey, setIdemKey] = useState(randomKey);
  const [items, setItems] = useState([{ name: '', quantity: 1, price: 100 }]);
  const [creating, setCreating] = useState(false);

  // AI support chat
  const [chatQuestion, setChatQuestion] = useState('');
  const [chatBusy, setChatBusy] = useState(false);
  const [chatHistory, setChatHistory] = useState<Array<{ q: string; res: SupportAskResponse }>>([]);

  // Payment state
  const [payBusy, setPayBusy] = useState(false);
  const [showWebhookPay, setShowWebhookPay] = useState(false);
  const [webhookSecret, setWebhookSecret] = useState(() => {
    try {
      return sessionStorage.getItem('tomato_webhook_secret') || '';
    } catch {
      return '';
    }
  });

  const token = session?.token || null;

  const activeRestaurant = useMemo(
    () => restaurants.find((r) => r.id === activeRestId) || null,
    [restaurants, activeRestId]
  );

  const fetchRestaurants = useCallback(async () => {
    setLoadingRestaurants(true);
    try {
      const list = await restaurantsApi.list(100);
      setRestaurants(list);
      setActiveRestId((curr) => (curr && list.some((r) => r.id === curr) ? curr : list[0]?.id || null));
    } catch (err) {
      pushError(err, 'Failed to load restaurants from backend');
    } finally {
      setLoadingRestaurants(false);
    }
  }, [pushError]);

  useEffect(() => {
    fetchRestaurants();
  }, [fetchRestaurants]);

  useEffect(() => {
    if (!activeRestId) {
      setMenuItems([]);
      return;
    }
    let active = true;
    setLoadingMenu(true);
    restaurantsApi
      .menu(activeRestId)
      .then((list) => {
        if (active) setMenuItems(list);
      })
      .catch((err) => {
        if (active) {
          setMenuItems([]);
          pushError(err);
        }
      })
      .finally(() => {
        if (active) setLoadingMenu(false);
      });
    return () => {
      active = false;
    };
  }, [activeRestId, pushError]);

  const appendLog = useCallback((line: string) => {
    const ts = new Date().toISOString().slice(11, 19);
    setEventLog((prev) => [`[${ts}] ${line}`, ...prev].slice(0, 60));
  }, []);

  const fetchOrders = useCallback(async () => {
    if (!token) return;
    setLoadingOrders(true);
    try {
      const list = await ordersApi.listMine(token, statusFilter || undefined, 50);
      setOrders(list);
      if (!selectedId && list.length > 0) setSelectedId(list[0].id);
    } catch (err) {
      pushError(err);
    } finally {
      setLoadingOrders(false);
    }
  }, [token, statusFilter, selectedId, pushError]);

  useEffect(() => {
    fetchOrders();
  }, [fetchOrders]);

  useEffect(() => {
    if (!token || !selectedId) {
      setSelectedOrder(null);
      return;
    }
    let active = true;
    ordersApi
      .get(token, selectedId)
      .then((dto) => {
        if (!active) return;
        setSelectedOrder(dto);
        if (dto.rider?.lat != null && dto.rider?.lng != null) {
          setRiderPos({ lat: dto.rider.lat, lng: dto.rider.lng });
          setTrail([[dto.rider.lat, dto.rider.lng]]);
        } else {
          setRiderPos(null);
          setTrail([]);
        }
        setEtaText(dto.eta ? `${dto.eta.seconds}s · ${dto.eta.phase} · ${dto.eta.confidence}` : null);
      })
      .catch((err) => {
        if (active) pushError(err);
      });
    setEventLog([]);
    return () => {
      active = false;
    };
  }, [token, selectedId, pushError]);

  const sseState = useSSEStream(
    selectedId && token ? `/api/orders/${encodeURIComponent(selectedId)}/track` : null,
    token,
    {
      snapshot: (data) => {
        const d = data as {
          status?: string;
          dispatch_status?: string;
          rider?: { lat?: number; lng?: number };
          eta?: { seconds: number; phase: string; confidence: string };
        };
        setSelectedOrder((prev) =>
          prev
            ? {
                ...prev,
                status: (d.status as OrderDTO['status']) || prev.status,
                dispatch_status: (d.dispatch_status as OrderDTO['dispatch_status']) || prev.dispatch_status,
              }
            : prev
        );
        if (d.rider?.lat != null && d.rider?.lng != null) {
          setRiderPos({ lat: d.rider.lat, lng: d.rider.lng });
          setTrail((prev) => [...prev, [d.rider!.lat!, d.rider!.lng!] as [number, number]].slice(-60));
        }
        if (d.eta) setEtaText(`${d.eta.seconds}s · ${d.eta.phase} · ${d.eta.confidence}`);
        appendLog(`snapshot: ${d.status} / ${d.dispatch_status}`);
      },
      status: (data) => {
        const d = data as { from?: string; to?: string; actor?: string };
        if (d.to) {
          setSelectedOrder((prev) => (prev ? { ...prev, status: d.to as OrderDTO['status'] } : prev));
          setOrders((prev) => prev.map((o) => (o.id === selectedId ? { ...o, status: d.to as OrderDTO['status'] } : o)));
        }
        appendLog(`status: ${d.from || ''} -> ${d.to} (${d.actor || ''})`);
      },
      location: (data) => {
        const d = data as { lat: number; lng: number };
        setRiderPos({ lat: d.lat, lng: d.lng });
        setTrail((prev) => [...prev, [d.lat, d.lng] as [number, number]].slice(-60));
        appendLog(`location: ${d.lat.toFixed(5)}, ${d.lng.toFixed(5)}`);
      },
      eta: (data) => {
        const d = data as { seconds: number; phase: string; confidence: string };
        setEtaText(`${d.seconds}s · ${d.phase} · ${d.confidence}`);
        appendLog(`eta: ${d.seconds}s (${d.phase})`);
      },
      end: (data) => {
        appendLog(`end: ${JSON.stringify(data)}`);
      },
    }
  );

  // Cart helpers
  const updateCartQty = (item: MenuItemDTO, delta: number) => {
    setCart((prev) => {
      const existing = prev[item.id];
      const nextQty = (existing?.qty || 0) + delta;
      if (nextQty <= 0) {
        const copy = { ...prev };
        delete copy[item.id];
        return copy;
      }
      return { ...prev, [item.id]: { item, qty: nextQty } };
    });
  };

  const cartEntries = useMemo(() => Object.values(cart), [cart]);
  const cartSubtotal = useMemo(
    () => cartEntries.reduce((sum, entry) => sum + entry.item.price * entry.qty, 0),
    [cartEntries]
  );
  const cartRoadKm = useMemo(() => {
    if (!activeRestaurant) return 0;
    const R = 6371;
    const dLat = ((cartDropoff.lat - activeRestaurant.lat) * Math.PI) / 180;
    const dLng = ((cartDropoff.lng - activeRestaurant.lng) * Math.PI) / 180;
    const s1 = Math.sin(dLat / 2);
    const s2 = Math.sin(dLng / 2);
    const x =
      s1 * s1 +
      Math.cos((activeRestaurant.lat * Math.PI) / 180) * Math.cos((cartDropoff.lat * Math.PI) / 180) * s2 * s2;
    return 2 * R * Math.atan2(Math.sqrt(x), Math.sqrt(1 - x)) * 1.3;
  }, [activeRestaurant, cartDropoff]);
  const cartDeliveryFee = useMemo(
    () => Math.round(cartRoadKm * pricing.rate_per_km * 100) / 100,
    [cartRoadKm, pricing.rate_per_km]
  );
  const cartGst = useMemo(
    () => Math.round((cartSubtotal + cartDeliveryFee) * pricing.gst_rate * 100) / 100,
    [cartSubtotal, cartDeliveryFee, pricing.gst_rate]
  );
  const cartTotal = useMemo(
    () => Math.round((cartSubtotal + cartDeliveryFee + cartGst) * 100) / 100,
    [cartSubtotal, cartDeliveryFee, cartGst]
  );

  const placeOrderFromCart = async () => {
    if (!token) {
      push({ title: 'SIGN IN REQUIRED', message: 'Sign in as a CUSTOMER on Accounts to place orders.', variant: 'error' });
      return;
    }
    if (!activeRestaurant || cartEntries.length === 0) return;
    setPlacingCart(true);
    try {
      const { order, replayed } = await ordersApi.create(token, randomKey(), {
        restaurant_id: activeRestaurant.id,
        items: cartEntries.map((e) => ({
          menu_item_id: e.item.id,
          name: e.item.name,
          quantity: e.qty,
          price: e.item.price,
        })),
        dropoff: cartDropoff,
      });
      push({
        title: replayed ? 'IDEMPOTENT REPLAY' : 'ORDER PLACED',
        message: `Order ${order.id.slice(0, 8)} created (₹${order.total.toFixed(2)})`,
        variant: 'highlight',
      });
      setCart({});
      setSelectedId(order.id);
      setView('orders');
      await fetchOrders();
    } catch (err) {
      pushError(err);
    } finally {
      setPlacingCart(false);
    }
  };

  const mapMarkers = useMemo<MapMarker[]>(() => {
    if (!selectedOrder) return [];
    const list: MapMarker[] = [
      { id: 'pickup', lat: selectedOrder.pickup.lat, lng: selectedOrder.pickup.lng, label: 'PICKUP', kind: 'pickup' },
      { id: 'dropoff', lat: selectedOrder.dropoff.lat, lng: selectedOrder.dropoff.lng, label: 'DROPOFF', kind: 'dropoff' },
    ];
    if (riderPos) {
      list.push({ id: 'rider', lat: riderPos.lat, lng: riderPos.lng, label: 'RIDER', kind: 'rider' });
    }
    return list;
  }, [selectedOrder, riderPos]);

  const handleCreateOrder = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token) return;
    setCreating(true);
    try {
      const cleanedRest = restId.trim();
      const { order, replayed } = await ordersApi.create(token, idemKey.trim() || randomKey(), {
        restaurant_id: cleanedRest,
        items: items.map((i) => ({ name: i.name.trim() || 'Item', quantity: Number(i.quantity) || 1, price: Number(i.price) || 100 })),
        dropoff,
      });
      if (restName.trim()) {
        addSavedRestaurant({ id: cleanedRest, name: restName.trim() });
      }
      push({
        title: replayed ? 'IDEMPOTENT REPLAY' : 'ORDER CREATED',
        message: replayed
          ? `Replayed existing order ${order.id.slice(0, 8)} (Idempotent-Replayed: true)`
          : `Order ${order.id.slice(0, 8)} placed (₹${order.total.toFixed(2)})`,
        variant: 'highlight',
      });
      setSelectedId(order.id);
      setView('orders');
      setCreateOpen(false);
      await fetchOrders();
    } catch (err) {
      pushError(err);
    } finally {
      setCreating(false);
    }
  };

  const handleCancel = async () => {
    if (!token || !selectedOrder) return;
    try {
      const updated = await ordersApi.updateStatus(token, selectedOrder.id, 'CANCELLED', 'Customer cancelled');
      setSelectedOrder(updated);
      push({ title: 'ORDER CANCELLED', message: updated.id.slice(0, 8), variant: 'default' });
      fetchOrders();
    } catch (err) {
      pushError(err);
    }
  };

  const refreshSelectedOrder = async () => {
    if (!token || !selectedOrder) return;
    try {
      const dto = await ordersApi.get(token, selectedOrder.id);
      setSelectedOrder(dto);
      setOrders((prev) => prev.map((o) => (o.id === dto.id ? dto : o)));
    } catch {
      // ignore
    }
  };

  const handleMockPay = async () => {
    if (!selectedOrder) return;
    setPayBusy(true);
    try {
      await paymentsApi.mockCheckout(selectedOrder.id, 'succeeded');
      push({
        title: 'PAYMENT QUEUED',
        message: 'Mock payment webhook queued. Updating order shortly…',
        variant: 'highlight',
      });
      setTimeout(refreshSelectedOrder, 2000);
    } catch (err) {
      setShowWebhookPay(true);
      pushError(err, 'Mock checkout disabled on backend — use Signed Webhook below.');
    } finally {
      setPayBusy(false);
    }
  };

  const handleSignedWebhookPay = async (outcome: 'payment.succeeded' | 'payment.failed') => {
    if (!selectedOrder) return;
    const secret = webhookSecret.trim();
    if (!secret) {
      push({ title: 'SECRET REQUIRED', message: 'Enter your PAYMENT_WEBHOOK_SECRET to sign the test event.', variant: 'error' });
      return;
    }
    try {
      sessionStorage.setItem('tomato_webhook_secret', secret);
    } catch {
      // ignore
    }
    setPayBusy(true);
    try {
      const rawBody = JSON.stringify({
        id: `evt_ui_${Date.now()}_${Math.random().toString(36).slice(2, 7)}`,
        type: outcome,
        data: {
          order_id: selectedOrder.id,
          amount: Number(selectedOrder.total.toFixed(2)),
        },
      });
      const sig = await signWebhookPayload(secret, rawBody);
      const res = await paymentsApi.sendSignedWebhook(sig, rawBody);
      push({
        title: res.duplicate ? 'DUPLICATE IGNORED' : outcome === 'payment.succeeded' ? 'PAYMENT SUCCEEDED' : 'PAYMENT FAILED',
        message: `Webhook delivered for ${selectedOrder.id.slice(0, 8)} (₹${selectedOrder.total.toFixed(2)})`,
        variant: 'highlight',
      });
      await refreshSelectedOrder();
    } catch (err) {
      pushError(err);
    } finally {
      setPayBusy(false);
    }
  };

  const handleAskSupport = async (e: React.FormEvent) => {
    e.preventDefault();
    await sendSupportQuestion(chatQuestion);
  };

  const sendSupportQuestion = async (raw: string) => {
    if (!token || !raw.trim() || chatBusy) return;
    const q = raw.trim();
    setChatBusy(true);
    try {
      const res = await supportApi.ask(token, q, selectedId || undefined);
      setChatHistory((prev) => [{ q, res }, ...prev]);
      setChatQuestion('');
    } catch (err) {
      pushError(err);
    } finally {
      setChatBusy(false);
    }
  };

  const suggestedQuestions = [
    'Where is my order?',
    'What is my ETA?',
    'Why is my order delayed?',
    'Has a rider been assigned?',
    'What is the price of my order?',
  ];

  const stepIndex = selectedOrder ? STATUS_STEPS.indexOf(selectedOrder.status) : -1;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="border-b border-[#646363]/40 pb-4 flex flex-col sm:flex-row sm:items-end justify-between gap-3">
        <div>
          <h1 className="text-xl font-bold tracking-tight">Customer Portal</h1>
          <p className="text-xs text-[#646363] mt-1 font-mono">
            Live restaurants &amp; menus from PostgreSQL, idempotent orders, SSE tracking, and AI support.
          </p>
        </div>
        <div className="flex items-center gap-2 flex-wrap">
          <div className="flex p-0.5 rounded-lg border border-[#646363]/40 bg-[#0c0c0c]">
            <button
              onClick={() => setView('browse')}
              className={`px-3 py-1.5 rounded-md text-xs font-medium cursor-pointer flex items-center gap-1.5 transition-colors ${
                view === 'browse' ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold' : 'text-[#646363] hover:text-[#dfdfdf]'
              }`}
            >
              <Store className="w-3.5 h-3.5" />
              Restaurants ({restaurants.length})
            </button>
            <button
              onClick={() => setView('orders')}
              className={`px-3 py-1.5 rounded-md text-xs font-medium cursor-pointer flex items-center gap-1.5 transition-colors ${
                view === 'orders' ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold' : 'text-[#646363] hover:text-[#dfdfdf]'
              }`}
            >
              <ShoppingBag className="w-3.5 h-3.5" />
              Orders ({orders.length})
            </button>
          </div>
          {session && (
            <button
              onClick={() => {
                setIdemKey(randomKey());
                if (!restId && restaurants[0]) setRestId(restaurants[0].id);
                setCreateOpen(true);
              }}
              className="mono-btn-secondary"
            >
              <Plus className="w-3.5 h-3.5" />
              Custom Order
            </button>
          )}
        </div>
      </div>

      {/* BROWSE RESTAURANTS VIEW */}
      {view === 'browse' && (
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
          {/* Restaurant List */}
          <div className="lg:col-span-4 space-y-2.5">
            <div className="flex items-center justify-between">
              <span className="text-[11px] font-mono uppercase tracking-wider text-[#646363]">
                Restaurants ({restaurants.length})
              </span>
              <button
                onClick={fetchRestaurants}
                disabled={loadingRestaurants}
                className="text-[11px] font-mono text-[#646363] hover:text-[#dfdfdf] inline-flex items-center gap-1 cursor-pointer"
              >
                <RefreshCw className={`w-3 h-3 ${loadingRestaurants ? 'animate-spin' : ''}`} />
                Refresh
              </button>
            </div>

            {loadingRestaurants && restaurants.length === 0 ? (
              <div className="mono-card p-6 text-center text-xs text-[#646363]">Loading restaurants…</div>
            ) : restaurants.length === 0 ? (
              <div className="mono-card p-6 text-center text-xs text-[#646363] space-y-2">
                <div>No restaurants found on the backend.</div>
                <div className="text-[10px] font-mono">
                  Deploy the updated backend with <code className="text-[#dfdfdf]">GET /api/restaurants</code> and run <code className="text-[#dfdfdf]">tomato seed</code>.
                </div>
              </div>
            ) : (
              restaurants.map((r) => {
                const active = activeRestId === r.id;
                return (
                  <button
                    key={r.id}
                    onClick={() => {
                      if (activeRestId !== r.id) setCart({});
                      setActiveRestId(r.id);
                    }}
                    className={`w-full text-left mono-card p-3.5 cursor-pointer transition-colors ${
                      active ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.07]' : 'hover:border-[#646363]'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <div className="min-w-0">
                        <div className="text-sm font-semibold truncate">{r.name}</div>
                        <div className="text-[10px] font-mono text-[#646363] mt-0.5 truncate">
                          {r.lat.toFixed(4)}, {r.lng.toFixed(4)}
                        </div>
                      </div>
                      <StatusBadge value="LIVE" solid />
                    </div>
                    <div className="mt-2.5 flex items-center gap-3 text-[10px] font-mono text-[#646363]">
                      <span className="inline-flex items-center gap-1">
                        <Clock className="w-3 h-3" /> {Math.round(r.prep_estimate_s / 60)} min prep
                      </span>
                      <span className="truncate">{r.id.slice(0, 8)}…</span>
                    </div>
                  </button>
                );
              })
            )}
          </div>

          {/* Menu & Cart */}
          <div className="lg:col-span-8 space-y-5">
            {activeRestaurant ? (
              <>
                <div className="mono-card p-5 space-y-4">
                  <div className="flex items-start justify-between gap-2 border-b border-[#646363]/30 pb-3">
                    <div>
                      <div className="flex items-center gap-2">
                        <h2 className="text-base font-bold">{activeRestaurant.name}</h2>
                        <StatusBadge value="LIVE" solid />
                      </div>
                      <p className="text-[11px] font-mono text-[#646363] mt-0.5">
                        {Math.round(activeRestaurant.prep_estimate_s / 60)} min prep · {activeRestaurant.id}
                      </p>
                    </div>
                  </div>

                  {loadingMenu ? (
                    <div className="text-xs text-[#646363] py-6 text-center">Loading menu…</div>
                  ) : menuItems.length === 0 ? (
                    <div className="text-xs text-[#646363] py-6 text-center border border-dashed border-[#646363]/40 rounded-lg space-y-2">
                      <div>No menu items seeded for this restaurant.</div>
                      <button
                        onClick={() => {
                          setRestId(activeRestaurant.id);
                          setIdemKey(randomKey());
                          setCreateOpen(true);
                        }}
                        className="mono-btn-secondary mt-2"
                      >
                        Create Custom Order
                      </button>
                    </div>
                  ) : (
                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                      {menuItems.map((item) => {
                        const qty = cart[item.id]?.qty || 0;
                        return (
                          <div key={item.id} className="rounded-lg border border-[#646363]/40 p-3.5 flex items-center justify-between gap-3">
                            <div className="min-w-0">
                              <div className="text-xs font-semibold truncate">{item.name}</div>
                              <div className="text-xs font-mono text-[#646363] mt-1">₹{item.price.toFixed(2)}</div>
                            </div>
                            {qty === 0 ? (
                              <button
                                onClick={() => updateCartQty(item, 1)}
                                className="mono-btn-secondary py-1 px-2.5 text-[11px] shrink-0"
                              >
                                <Plus className="w-3 h-3" /> Add
                              </button>
                            ) : (
                              <div className="inline-flex items-center gap-2 border border-[#dfdfdf] rounded-md px-1.5 py-0.5 shrink-0">
                                <button onClick={() => updateCartQty(item, -1)} className="cursor-pointer p-0.5">
                                  <Minus className="w-3 h-3" />
                                </button>
                                <span className="text-xs font-mono font-bold min-w-[14px] text-center">{qty}</span>
                                <button onClick={() => updateCartQty(item, 1)} className="cursor-pointer p-0.5">
                                  <Plus className="w-3 h-3" />
                                </button>
                              </div>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  )}
                </div>

                {/* Cart & Checkout */}
                <div className="mono-card p-5 space-y-4">
                  <div className="flex items-center justify-between">
                    <h3 className="text-xs font-mono font-bold uppercase tracking-wider">Your Cart</h3>
                    <span className="text-[11px] font-mono text-[#646363]">
                      {cartEntries.reduce((s, e) => s + e.qty, 0)} item(s)
                    </span>
                  </div>

                  {cartEntries.length === 0 ? (
                    <div className="text-xs text-[#646363] py-6 text-center border border-dashed border-[#646363]/40 rounded-lg">
                      Add menu items from <span className="text-[#dfdfdf]">{activeRestaurant.name}</span> to place an order.
                    </div>
                  ) : (
                    <>
                      <div className="space-y-2">
                        {cartEntries.map(({ item, qty }) => (
                          <div key={item.id} className="flex items-center justify-between text-xs font-mono">
                            <span>
                              {qty}× {item.name}
                            </span>
                            <span>₹{(item.price * qty).toFixed(2)}</span>
                          </div>
                        ))}
                        <div className="border-t border-[#646363]/30 pt-2 space-y-1.5 text-xs font-mono">
                          <div className="flex items-center justify-between text-[#b5b5b5]">
                            <span>Item Cost</span>
                            <span>₹{cartSubtotal.toFixed(2)}</span>
                          </div>
                          <div className="flex items-center justify-between text-[#b5b5b5]">
                            <span>
                              Delivery ({cartRoadKm.toFixed(2)} km × ₹{pricing.rate_per_km.toFixed(2)}/km)
                            </span>
                            <span>₹{cartDeliveryFee.toFixed(2)}</span>
                          </div>
                          <div className="flex items-center justify-between text-[#b5b5b5]">
                            <span>GST ({Math.round(pricing.gst_rate * 100)}%)</span>
                            <span>₹{cartGst.toFixed(2)}</span>
                          </div>
                          <div className="border-t border-[#646363]/30 pt-2 flex items-center justify-between text-sm font-bold">
                            <span>Total</span>
                            <span>₹{cartTotal.toFixed(2)}</span>
                          </div>
                        </div>
                      </div>

                      <div className="space-y-1.5">
                        <div className="flex items-center justify-between text-[10px] font-mono text-[#646363]">
                          <span className="uppercase tracking-wider">Dropoff Location (click map)</span>
                          <span className="text-[#dfdfdf]">
                            {cartDropoff.lat.toFixed(5)}, {cartDropoff.lng.toFixed(5)}
                          </span>
                        </div>
                        <MapView
                          center={[cartDropoff.lat, cartDropoff.lng]}
                          markers={[
                            { id: 'pickup', lat: activeRestaurant.lat, lng: activeRestaurant.lng, label: 'PICKUP', kind: 'pickup' },
                            { id: 'drop', lat: cartDropoff.lat, lng: cartDropoff.lng, label: 'DROPOFF', kind: 'dropoff' },
                          ]}
                          onPick={(lat, lng) => setCartDropoff({ lat, lng })}
                          fitBounds={false}
                          className="h-[170px] w-full"
                        />
                      </div>

                      <div className="flex justify-end gap-2">
                        <button onClick={() => setCart({})} className="mono-btn-secondary">
                          Clear
                        </button>
                        <button onClick={placeOrderFromCart} disabled={placingCart} className="mono-btn-primary">
                          {placingCart ? 'Placing...' : 'Place Order'}
                        </button>
                      </div>
                    </>
                  )}
                </div>
              </>
            ) : (
              <div className="mono-card p-12 text-center text-xs text-[#646363]">
                Select a restaurant to view its menu.
              </div>
            )}
          </div>
        </div>
      )}

      {/* ORDERS & TRACKING VIEW */}
      {view === 'orders' && (
        <div className="space-y-4">
          <div className="flex items-center justify-between gap-2 flex-wrap">
            <div className="flex gap-1.5 flex-wrap">
              {['', 'PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED'].map((st) => (
                <button
                  key={st || 'ALL'}
                  onClick={() => setStatusFilter(st)}
                  className={`px-2 py-1 rounded border text-[10px] font-mono uppercase cursor-pointer transition-colors ${
                    statusFilter === st
                      ? 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf] font-semibold'
                      : 'text-[#646363] border-[#646363]/40 hover:text-[#dfdfdf]'
                  }`}
                >
                  {st || 'ALL'}
                </button>
              ))}
            </div>
            {session && (
              <button onClick={fetchOrders} disabled={loadingOrders} className="mono-btn-secondary py-1.5">
                <RefreshCw className={`w-3.5 h-3.5 ${loadingOrders ? 'animate-spin' : ''}`} />
                Refresh
              </button>
            )}
          </div>

          {!session ? (
            <div className="mono-card p-8 text-center text-xs text-[#646363]">
              Sign in as a <span className="text-[#dfdfdf]">CUSTOMER</span> on Accounts to view your orders.
            </div>
          ) : (
            <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
              <div className="lg:col-span-4 space-y-2 max-h-[680px] overflow-y-auto pr-1">
                {orders.length === 0 ? (
                  <div className="mono-card p-6 text-center text-xs text-[#646363]">
                    No orders yet. Pick a restaurant in <span className="text-[#dfdfdf]">Restaurants</span>.
                  </div>
                ) : (
                  orders.map((o) => {
                    const active = selectedId === o.id;
                    return (
                      <button
                        key={o.id}
                        onClick={() => setSelectedId(o.id)}
                        className={`w-full text-left mono-card p-3.5 cursor-pointer transition-colors ${
                          active ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.07]' : 'hover:border-[#646363]'
                        }`}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="font-mono text-xs font-semibold truncate">{o.id.slice(0, 10)}…</span>
                          <StatusBadge value={o.status} />
                        </div>
                        <div className="mt-2 flex items-center justify-between text-[11px] font-mono text-[#646363]">
                          <span>₹{o.total.toFixed(2)} · {o.items.length} item(s)</span>
                          <span>{o.payment_status}</span>
                        </div>
                      </button>
                    );
                  })
                )}
              </div>

              <div className="lg:col-span-8 space-y-5">
                {selectedOrder ? (
                  <>
                    <div className="mono-card p-5 space-y-4">
                      <div className="flex flex-wrap items-start justify-between gap-3">
                        <div>
                          <div className="flex items-center gap-2.5 flex-wrap">
                            <h2 className="font-mono text-sm font-bold">{selectedOrder.id}</h2>
                            <StatusBadge value={sseState} />
                          </div>
                          <div className="flex items-center gap-2 mt-2 flex-wrap">
                            <StatusBadge value={selectedOrder.status} />
                            <StatusBadge value={selectedOrder.dispatch_status} />
                            <StatusBadge value={selectedOrder.payment_status} />
                          </div>
                        </div>
                        <div className="flex items-center gap-2">
                          <div className="text-right font-mono mr-2">
                            <div className="text-sm font-bold">₹{selectedOrder.total.toFixed(2)}</div>
                            <div className="text-[10px] text-[#646363]">
                              Items ₹{selectedOrder.subtotal.toFixed(2)} · Del ₹{selectedOrder.delivery_fee.toFixed(2)} · GST ₹{(selectedOrder.tax ?? Math.max(0, selectedOrder.total - selectedOrder.subtotal - selectedOrder.delivery_fee)).toFixed(2)}
                            </div>
                            <div className="text-[10px] text-[#646363]">ETA: {etaText || '—'}</div>
                          </div>
                          {selectedOrder.status !== 'DELIVERED' && selectedOrder.status !== 'CANCELLED' && (
                            <button onClick={handleCancel} className="mono-btn-secondary text-[11px] py-1.5 px-2.5">
                              Cancel
                            </button>
                          )}
                        </div>
                      </div>

                      {selectedOrder.status !== 'CANCELLED' && (
                        <div className="grid grid-cols-5 gap-2 pt-2">
                          {STATUS_STEPS.map((st, idx) => {
                            const done = stepIndex >= idx;
                            return (
                              <div key={st} className="space-y-1.5">
                                <div className={`h-1 rounded-full ${done ? 'bg-[#dfdfdf]' : 'bg-[#646363]/30'}`} />
                                <div className={`text-[9px] font-mono uppercase tracking-wider truncate ${done ? 'text-[#dfdfdf]' : 'text-[#646363]'}`}>
                                  {st}
                                </div>
                              </div>
                            );
                          })}
                        </div>
                      )}

                      <MapView
                        center={[selectedOrder.pickup.lat, selectedOrder.pickup.lng]}
                        markers={mapMarkers}
                        polyline={trail.length >= 2 ? trail : undefined}
                        className="h-[300px] w-full"
                      />

                      {/* Payment Panel for unpaid orders */}
                      {selectedOrder.payment_status !== 'PAID' && selectedOrder.status !== 'CANCELLED' && (
                        <div className="rounded-lg border border-[#dfdfdf]/50 p-4 space-y-3 bg-[#dfdfdf]/[0.03]">
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <div className="flex items-center gap-2">
                              <CreditCard className="w-4 h-4 text-[#dfdfdf]" />
                              <div>
                                <div className="text-xs font-mono font-bold uppercase tracking-wider">Payment Required</div>
                                <div className="text-[10px] font-mono text-[#646363]">
                                  Amount due: ₹{selectedOrder.total.toFixed(2)} · status: {selectedOrder.payment_status}
                                </div>
                              </div>
                            </div>
                            <div className="flex items-center gap-2">
                              <button
                                onClick={handleMockPay}
                                disabled={payBusy}
                                className="mono-btn-primary py-1.5 px-3 text-xs"
                              >
                                {payBusy ? 'Processing...' : `Pay ₹${selectedOrder.total.toFixed(2)}`}
                              </button>
                              <button
                                onClick={() => setShowWebhookPay((v) => !v)}
                                className="mono-btn-secondary py-1.5 px-2.5 text-[11px]"
                              >
                                {showWebhookPay ? 'Hide Webhook' : 'Signed Webhook'}
                              </button>
                            </div>
                          </div>

                          {showWebhookPay && (
                            <div className="border-t border-[#646363]/30 pt-3 space-y-2.5">
                              <div className="text-[10px] font-mono text-[#646363]">
                                Signs <code className="text-[#dfdfdf]">{"t=<unix>,v1=HMAC-SHA256"}</code> in-browser and sends to{' '}
                                <code className="text-[#dfdfdf]">POST /api/payments/webhook</code>.
                              </div>
                              <div className="flex flex-col sm:flex-row gap-2">
                                <input
                                  type="password"
                                  className="mono-input font-mono text-xs flex-1"
                                  value={webhookSecret}
                                  onChange={(e) => setWebhookSecret(e.target.value)}
                                  placeholder="Enter PAYMENT_WEBHOOK_SECRET (whsec_...)"
                                />
                                <button
                                  type="button"
                                  disabled={payBusy || !webhookSecret.trim()}
                                  onClick={() => handleSignedWebhookPay('payment.succeeded')}
                                  className="mono-btn-primary shrink-0"
                                >
                                  Pay Succeeded
                                </button>
                                <button
                                  type="button"
                                  disabled={payBusy || !webhookSecret.trim()}
                                  onClick={() => handleSignedWebhookPay('payment.failed')}
                                  className="mono-btn-secondary shrink-0"
                                >
                                  Pay Failed
                                </button>
                              </div>
                            </div>
                          )}
                        </div>
                      )}

                      <div className="border-t border-[#646363]/30 pt-3 flex flex-wrap gap-2">
                        {selectedOrder.items.map((it, i) => (
                          <span key={i} className="text-[11px] font-mono px-2 py-1 rounded border border-[#646363]/40">
                            {it.quantity}× {it.name} (₹{it.unit_price.toFixed(2)})
                          </span>
                        ))}
                      </div>

                      <div className="border-t border-[#646363]/30 pt-3">
                        <button
                          onClick={() => setShowLog((v) => !v)}
                          className="flex items-center gap-1.5 text-[11px] font-mono uppercase tracking-wider text-[#646363] hover:text-[#dfdfdf] cursor-pointer"
                        >
                          {showLog ? <ChevronUp className="w-3.5 h-3.5" /> : <ChevronDown className="w-3.5 h-3.5" />}
                          SSE Event Log ({eventLog.length})
                        </button>
                        {showLog && (
                          <pre className="mt-2 p-3 rounded-lg border border-[#646363]/30 bg-[#0c0c0c] text-[10px] font-mono text-[#dfdfdf]/80 max-h-40 overflow-y-auto whitespace-pre-wrap">
                            {eventLog.length ? eventLog.join('\n') : 'Waiting for events...'}
                          </pre>
                        )}
                      </div>
                    </div>

                    <div className="mono-card p-5 space-y-4">
                      <div className="flex items-center justify-between">
                        <div className="flex items-center gap-2">
                          <Bot className="w-4 h-4 text-[#dfdfdf]" />
                          <h3 className="text-xs font-mono font-bold uppercase tracking-wider">Grounded AI Support</h3>
                        </div>
                        <span className="text-[10px] font-mono text-[#646363]">POST /api/support/ask</span>
                      </div>

                      <form onSubmit={handleAskSupport} className="flex gap-2">
                        <input
                          className="mono-input text-xs"
                          value={chatQuestion}
                          onChange={(e) => setChatQuestion(e.target.value)}
                          placeholder="Ask about status, ETA, rider, delay, or price..."
                        />
                        <button type="submit" disabled={chatBusy || !chatQuestion.trim()} className="mono-btn-primary shrink-0">
                          <Send className="w-3.5 h-3.5" />
                          Ask
                        </button>
                      </form>

                      <div className="flex flex-wrap gap-1.5">
                        {suggestedQuestions.map((sq) => (
                          <button
                            key={sq}
                            type="button"
                            disabled={chatBusy}
                            onClick={() => sendSupportQuestion(sq)}
                            className="px-2.5 py-1 rounded-full border border-[#646363]/50 text-[11px] font-mono text-[#dfdfdf]/80 hover:border-[#dfdfdf] hover:text-[#dfdfdf] cursor-pointer transition-colors disabled:opacity-40"
                          >
                            {sq}
                          </button>
                        ))}
                      </div>

                      {chatHistory.length > 0 && (
                        <div className="space-y-3 max-h-80 overflow-y-auto pr-1">
                          {chatHistory.map((item, idx) => (
                            <div key={idx} className="rounded-lg border border-[#646363]/40 p-3 space-y-2">
                              <div className="text-[11px] font-mono text-[#646363]">&gt; {item.q}</div>
                              <div className="text-xs text-[#dfdfdf] leading-relaxed">{item.res.answer}</div>
                              <div className="flex items-center gap-1.5 flex-wrap pt-1">
                                <StatusBadge value={item.res.mode} />
                                <StatusBadge value={item.res.intent} />
                                {item.res.grounded && <StatusBadge value="GROUNDED" solid />}
                                {item.res.tool_calls?.map((tc, i) => (
                                  <span key={i} className="text-[10px] font-mono px-1.5 py-0.5 rounded border border-[#646363]/40 text-[#646363]">
                                    {tc.name}
                                  </span>
                                ))}
                              </div>
                            </div>
                          ))}
                        </div>
                      )}
                    </div>
                  </>
                ) : (
                  <div className="mono-card p-12 text-center text-xs text-[#646363]">
                    Select an order to inspect live SSE tracking and AI support.
                  </div>
                )}
              </div>
            </div>
          )}
        </div>
      )}

      {/* Custom UUID Order Modal */}
      {createOpen && (
        <div className="fixed inset-0 z-[9998] bg-[#0c0c0c]/90 flex items-center justify-center p-4 overflow-y-auto">
          <form onSubmit={handleCreateOrder} className="mono-card bg-[#0c0c0c] w-full max-w-2xl p-5 space-y-4 my-8">
            <div className="flex items-center justify-between border-b border-[#646363]/40 pb-3">
              <h3 className="text-sm font-mono font-bold uppercase tracking-wider">Create Custom Order</h3>
              <button type="button" onClick={() => setCreateOpen(false)} className="text-[#646363] hover:text-[#dfdfdf] cursor-pointer">
                <X className="w-4 h-4" />
              </button>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">
                  Restaurant UUID
                </label>
                <input
                  className="mono-input font-mono text-xs"
                  required
                  value={restId}
                  onChange={(e) => setRestId(e.target.value)}
                  placeholder="UUID"
                />
              </div>
              <div>
                <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">
                  Save As (Optional Label)
                </label>
                <input
                  className="mono-input text-xs"
                  value={restName}
                  onChange={(e) => setRestName(e.target.value)}
                  placeholder="Restaurant label"
                />
              </div>
            </div>

            <div className="space-y-2">
              <div className="flex items-center justify-between">
                <label className="text-[11px] font-mono uppercase tracking-wider text-[#646363]">Items</label>
                <button
                  type="button"
                  onClick={() => setItems((prev) => [...prev, { name: '', quantity: 1, price: 100 }])}
                  className="text-[11px] font-mono text-[#dfdfdf] hover:underline cursor-pointer"
                >
                  + Add item
                </button>
              </div>
              {items.map((it, idx) => (
                <div key={idx} className="grid grid-cols-12 gap-2 items-center">
                  <input
                    className="mono-input text-xs col-span-6"
                    value={it.name}
                    onChange={(e) => setItems((prev) => prev.map((x, i) => (i === idx ? { ...x, name: e.target.value } : x)))}
                    placeholder="Item name"
                    required
                  />
                  <input
                    className="mono-input font-mono text-xs col-span-2"
                    type="number"
                    min={1}
                    max={100}
                    value={it.quantity}
                    onChange={(e) => setItems((prev) => prev.map((x, i) => (i === idx ? { ...x, quantity: Number(e.target.value) } : x)))}
                  />
                  <input
                    className="mono-input font-mono text-xs col-span-3"
                    type="number"
                    min={1}
                    step="0.01"
                    value={it.price}
                    onChange={(e) => setItems((prev) => prev.map((x, i) => (i === idx ? { ...x, price: Number(e.target.value) } : x)))}
                  />
                  <button
                    type="button"
                    disabled={items.length === 1}
                    onClick={() => setItems((prev) => prev.filter((_, i) => i !== idx))}
                    className="col-span-1 flex justify-center text-[#646363] hover:text-[#dfdfdf] disabled:opacity-30 cursor-pointer"
                  >
                    <Trash2 className="w-3.5 h-3.5" />
                  </button>
                </div>
              ))}
            </div>

            <div className="space-y-1.5">
              <div className="flex items-center justify-between text-[11px] font-mono text-[#646363]">
                <span className="uppercase tracking-wider">Dropoff Location (click map)</span>
                <span className="text-[#dfdfdf]">
                  {dropoff.lat.toFixed(5)}, {dropoff.lng.toFixed(5)}
                </span>
              </div>
              <MapView
                center={[dropoff.lat, dropoff.lng]}
                markers={[{ id: 'drop', lat: dropoff.lat, lng: dropoff.lng, label: 'DROPOFF', kind: 'dropoff' }]}
                onPick={(lat, lng) => setDropoff({ lat, lng })}
                fitBounds={false}
                className="h-[190px] w-full"
              />
            </div>

            <div>
              <div className="flex items-center justify-between mb-1">
                <label className="text-[11px] font-mono uppercase tracking-wider text-[#646363]">Idempotency-Key</label>
                <button
                  type="button"
                  onClick={() => setIdemKey(randomKey())}
                  className="text-[10px] font-mono text-[#dfdfdf] hover:underline cursor-pointer"
                >
                  Regenerate
                </button>
              </div>
              <input className="mono-input font-mono text-xs" value={idemKey} onChange={(e) => setIdemKey(e.target.value)} required />
            </div>

            <div className="flex justify-end gap-2 pt-2">
              <button type="button" onClick={() => setCreateOpen(false)} className="mono-btn-secondary">
                Cancel
              </button>
              <button type="submit" disabled={creating} className="mono-btn-primary">
                {creating ? 'Placing...' : 'Place Order'}
              </button>
            </div>
          </form>
        </div>
      )}
    </div>
  );
};
