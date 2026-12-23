import React, { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Activity,
  Bike,
  ChefHat,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Users,
} from 'lucide-react';
import { opsApi, restaurantsApi, ridersApi } from '@/lib/api';
import { useAuth } from '@/lib/auth';
import { getCookieJSON, setCookieJSON } from '@/lib/cookies';
import { MapMarker, MapView } from '@/components/MapView';
import { StatusBadge } from '@/components/StatusBadge';
import { useToast } from '@/components/Toast';
import {
  DelayResult,
  InvariantReport,
  OpsCustomerRow,
  OpsOrderSummary,
  OpsRiderRow,
  RestaurantDTO,
  RestaurantSummaryDTO,
  RiderEarningsSummaryDTO,
  SurgeCell,
} from '@/lib/types';

type AdminTab = 'overview' | 'customers' | 'restaurants' | 'riders';

function fmtDist(meters?: number): string {
  if (meters == null || !Number.isFinite(meters)) return '—';
  if (meters >= 1000) return `${(meters / 1000).toFixed(2)} km`;
  return `${Math.round(meters)} m`;
}

export const AdminOpsPage: React.FC = () => {
  const { session } = useAuth();
  const { push, pushError } = useToast();

  const adminPrefs = getCookieJSON<{ lateOnly?: boolean; windowParam?: string; tab?: AdminTab }>('tomato_admin_prefs', {});
  const [tab, setTab] = useState<AdminTab>(adminPrefs.tab || 'overview');
  const [invariants, setInvariants] = useState<InvariantReport | null>(null);
  const [riders, setRiders] = useState<OpsRiderRow[]>([]);
  const [customers, setCustomers] = useState<OpsCustomerRow[]>([]);
  const [restaurants, setRestaurants] = useState<RestaurantDTO[]>([]);
  const [surge, setSurge] = useState<SurgeCell[]>([]);
  const [delays, setDelays] = useState<{ summary: Record<string, number>; orders: DelayResult[] }>({ summary: {}, orders: [] });
  const [orders, setOrders] = useState<OpsOrderSummary[]>([]);
  const [lateOnly, setLateOnly] = useState(adminPrefs.lateOnly ?? false);
  const [windowParam, setWindowParam] = useState(adminPrefs.windowParam || '1h');
  const [loading, setLoading] = useState(false);
  const [busyReassign, setBusyReassign] = useState<string | null>(null);
  const [ratePerKm, setRatePerKm] = useState('10');
  const [savingRate, setSavingRate] = useState(false);

  // Selected profile states
  const [selectedCustomerId, setSelectedCustomerId] = useState<string | null>(null);
  const [selectedRestaurantId, setSelectedRestaurantId] = useState<string | null>(null);
  const [selectedRestaurantSummary, setSelectedRestaurantSummary] = useState<RestaurantSummaryDTO | null>(null);
  const [loadingRestSummary, setLoadingRestSummary] = useState(false);
  const [selectedRiderId, setSelectedRiderId] = useState<string | null>(null);
  const [selectedRiderSummary, setSelectedRiderSummary] = useState<RiderEarningsSummaryDTO | null>(null);
  const [loadingRiderSummary, setLoadingRiderSummary] = useState(false);

  useEffect(() => {
    setCookieJSON('tomato_admin_prefs', { lateOnly, windowParam, tab });
  }, [lateOnly, windowParam, tab]);

  const token = session?.token || null;
  const isAdmin = session?.role === 'ADMIN';

  const fetchAll = useCallback(async () => {
    if (!token || !isAdmin) return;
    setLoading(true);
    try {
      const [inv, rid, cust, rest, srg, dly, ord, prc] = await Promise.all([
        opsApi.invariants(token),
        opsApi.riders(token),
        opsApi.customers(token).catch(() => []),
        restaurantsApi.list(200).catch(() => []),
        opsApi.surge(token),
        opsApi.delays(token, windowParam),
        opsApi.orders(token, lateOnly),
        opsApi.getPricing(token).catch(() => ({ rate_per_km: 10 })),
      ]);
      setInvariants(inv);
      setRiders(rid);
      setCustomers(cust);
      setRestaurants(rest);
      setSurge(srg);
      setDelays(dly);
      setOrders(ord);
      setRatePerKm(String(prc.rate_per_km));
      if (!selectedCustomerId && cust[0]) setSelectedCustomerId(cust[0].id);
      if (!selectedRestaurantId && rest[0]) setSelectedRestaurantId(rest[0].id);
      if (!selectedRiderId && rid[0]) setSelectedRiderId(rid[0].id);
    } catch (err) {
      pushError(err);
    } finally {
      setLoading(false);
    }
  }, [token, isAdmin, windowParam, lateOnly, pushError, selectedCustomerId, selectedRestaurantId, selectedRiderId]);

  useEffect(() => {
    fetchAll();
  }, [fetchAll]);

  // Fetch restaurant summary when selected
  useEffect(() => {
    if (!token || !isAdmin || !selectedRestaurantId) {
      setSelectedRestaurantSummary(null);
      return;
    }
    let active = true;
    setLoadingRestSummary(true);
    restaurantsApi
      .summary(token, selectedRestaurantId)
      .then((sum) => {
        if (active) setSelectedRestaurantSummary(sum);
      })
      .catch((err) => {
        if (active) {
          setSelectedRestaurantSummary(null);
          pushError(err);
        }
      })
      .finally(() => {
        if (active) setLoadingRestSummary(false);
      });
    return () => {
      active = false;
    };
  }, [token, isAdmin, selectedRestaurantId, pushError]);

  // Fetch rider summary when selected
  useEffect(() => {
    if (!token || !isAdmin || !selectedRiderId) {
      setSelectedRiderSummary(null);
      return;
    }
    let active = true;
    setLoadingRiderSummary(true);
    ridersApi
      .summary(token, selectedRiderId)
      .then((sum) => {
        if (active) setSelectedRiderSummary(sum);
      })
      .catch((err) => {
        if (active) {
          setSelectedRiderSummary(null);
          pushError(err);
        }
      })
      .finally(() => {
        if (active) setLoadingRiderSummary(false);
      });
    return () => {
      active = false;
    };
  }, [token, isAdmin, selectedRiderId, pushError]);

  const riderMarkers = useMemo<MapMarker[]>(() => {
    return riders
      .filter((r) => r.lat != null && r.lng != null)
      .map((r) => ({
        id: r.id,
        lat: r.lat!,
        lng: r.lng!,
        label: `${r.id.slice(0, 4)} (${r.active_load}/${r.capacity})`,
        kind: r.presence === 'ONLINE' ? 'rider' : 'rider-offline',
      }));
  }, [riders]);

  const selectedCustomer = useMemo(
    () => customers.find((c) => c.id === selectedCustomerId) || null,
    [customers, selectedCustomerId]
  );

  const selectedRestaurant = useMemo(
    () => restaurants.find((r) => r.id === selectedRestaurantId) || null,
    [restaurants, selectedRestaurantId]
  );

  const selectedRider = useMemo(
    () => riders.find((r) => r.id === selectedRiderId) || null,
    [riders, selectedRiderId]
  );

  const handleReassign = async (orderId: string) => {
    if (!token) return;
    setBusyReassign(orderId);
    try {
      await opsApi.reassign(token, orderId, 'ADMIN_UI_REASSIGN');
      push({ title: 'ORDER REASSIGNED', message: `${orderId.slice(0, 8)} returned to SEARCHING`, variant: 'highlight' });
      fetchAll();
    } catch (err) {
      pushError(err);
    } finally {
      setBusyReassign(null);
    }
  };

  const handleSaveRate = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!token) return;
    const val = Number(ratePerKm);
    if (!Number.isFinite(val) || val <= 0) {
      push({ title: 'INVALID RATE', message: 'Enter a positive ₹/km value.', variant: 'error' });
      return;
    }
    setSavingRate(true);
    try {
      const res = await opsApi.setPricing(token, val);
      setRatePerKm(String(res.rate_per_km));
      push({
        title: 'RATE UPDATED',
        message: `Dynamic rider delivery rate set to ₹${res.rate_per_km.toFixed(2)}/km`,
        variant: 'highlight',
      });
    } catch (err) {
      pushError(err);
    } finally {
      setSavingRate(false);
    }
  };

  if (!session || !isAdmin) {
    return (
      <div className="mono-card p-8 text-center space-y-3">
        <div className="text-sm font-mono uppercase tracking-wider">Admin JWT Required</div>
        <p className="text-xs text-[#646363]">
          Sign in with your <span className="text-[#dfdfdf]">ADMIN</span> account on the Accounts page to view live invariants, directories, surge, delays, and riders.
        </p>
      </div>
    );
  }

  const invariantKeys = ['i1', 'i2', 'i3', 'i4', 'i5', 'i6'] as const;
  const invariantLabels: Record<string, string> = {
    i1: 'I1 · Single Pending / Order',
    i2: 'I2 · Single Pending / Rider',
    i3: 'I3 · Single Accepted / Order',
    i4: 'I4 · Load Within Capacity',
    i5: 'I5 · Paid Before Accepted',
    i6: 'I6 · Rider IFF Assigned',
  };

  const tabs: Array<{ id: AdminTab; label: string; count?: number; icon: React.FC<{ className?: string }> }> = [
    { id: 'overview', label: 'Overview', icon: Activity },
    { id: 'customers', label: 'Customers', count: customers.length, icon: Users },
    { id: 'restaurants', label: 'Restaurants', count: restaurants.length, icon: ChefHat },
    { id: 'riders', label: 'Riders', count: riders.length, icon: Bike },
  ];

  return (
    <div className="space-y-6">
      <div className="border-b border-[#646363]/40 pb-4 flex flex-col sm:flex-row sm:items-end justify-between gap-3">
        <div>
          <h1 className="text-xl font-bold tracking-tight">Admin Operations</h1>
          <p className="text-xs text-[#646363] mt-1 font-mono">
            Live PostgreSQL invariants, customer/restaurant/rider directories, pricing, and diagnostics.
          </p>
        </div>
        <button onClick={fetchAll} disabled={loading} className="mono-btn-primary">
          <RefreshCw className={`w-3.5 h-3.5 ${loading ? 'animate-spin' : ''}`} />
          Refresh All
        </button>
      </div>

      {/* Admin Sub-menu */}
      <div className="flex flex-wrap gap-1.5 p-1 rounded-lg border border-[#646363]/40 bg-[#0c0c0c] w-fit">
        {tabs.map(({ id, label, count, icon: Icon }) => (
          <button
            key={id}
            onClick={() => setTab(id)}
            className={`px-3 py-1.5 rounded-md text-xs font-medium cursor-pointer flex items-center gap-1.5 transition-colors ${
              tab === id ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold' : 'text-[#646363] hover:text-[#dfdfdf]'
            }`}
          >
            <Icon className="w-3.5 h-3.5" />
            <span>{label}</span>
            {count != null && <span className="text-[10px] font-mono opacity-75">({count})</span>}
          </button>
        ))}
      </div>

      {/* OVERVIEW TAB */}
      {tab === 'overview' && (
        <>
          <div className="space-y-3">
            <div
              className={`rounded-xl border px-4 py-3 flex items-center justify-between ${
                invariants?.ok
                  ? 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf]'
                  : 'bg-[#0c0c0c] text-[#dfdfdf] border-[#dfdfdf]'
              }`}
            >
              <div className="flex items-center gap-2.5 font-mono text-xs font-bold uppercase tracking-wider">
                {invariants?.ok ? <ShieldCheck className="w-4 h-4" /> : <ShieldAlert className="w-4 h-4" />}
                {invariants ? (invariants.ok ? 'ALL INVARIANTS OK (I1–I6)' : 'INVARIANT VIOLATIONS DETECTED') : 'CHECKING INVARIANTS...'}
              </div>
              {invariants?.checked_at && (
                <span className="font-mono text-[10px] opacity-70">{new Date(invariants.checked_at).toLocaleTimeString()}</span>
              )}
            </div>

            <div className="grid grid-cols-2 md:grid-cols-3 lg:grid-cols-6 gap-3">
              {invariantKeys.map((k) => {
                const arr = invariants?.[k];
                const count = Array.isArray(arr) ? arr.length : 0;
                return (
                  <div key={k} className={`mono-card p-3 space-y-1 ${count > 0 ? 'border-[#dfdfdf] bg-[#dfdfdf]/10' : ''}`}>
                    <div className="text-[10px] font-mono text-[#646363] uppercase truncate" title={invariantLabels[k]}>
                      {k.toUpperCase()}
                    </div>
                    <div className="text-2xl font-mono font-bold">{count}</div>
                    <div className="text-[9px] font-mono text-[#646363] truncate">{invariantLabels[k].split('·')[1]?.trim()}</div>
                  </div>
                );
              })}
            </div>
          </div>

          <form onSubmit={handleSaveRate} className="mono-card p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3">
            <div>
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Dynamic Delivery Rate</h2>
              <p className="text-[11px] text-[#646363] mt-0.5 font-mono">
                Applied to total route distance (pickup + delivery) shown to riders when accepting offers.
              </p>
            </div>
            <div className="flex items-center gap-2 shrink-0">
              <div className="flex items-center border border-[#646363]/50 rounded-lg bg-[#0c0c0c] px-2.5">
                <span className="text-xs font-mono text-[#646363] mr-1">₹</span>
                <input
                  type="number"
                  min="0.5"
                  max="500"
                  step="0.5"
                  value={ratePerKm}
                  onChange={(e) => setRatePerKm(e.target.value)}
                  className="w-20 bg-transparent text-sm font-mono font-bold text-[#dfdfdf] py-1.5 outline-none"
                />
                <span className="text-[10px] font-mono text-[#646363] ml-1">/ km</span>
              </div>
              <button type="submit" disabled={savingRate} className="mono-btn-primary">
                {savingRate ? 'Saving...' : 'Save Rate'}
              </button>
            </div>
          </form>

          <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
            <div className="lg:col-span-8 mono-card p-4 space-y-3">
              <div className="flex items-center justify-between">
                <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Active Fleet Map</h2>
                <span className="text-[11px] font-mono text-[#646363]">
                  {riders.filter((r) => r.presence === 'ONLINE').length} online / {riders.length} total
                </span>
              </div>
              <MapView markers={riderMarkers} className="h-[320px] w-full" />
            </div>

            <div className="lg:col-span-4 mono-card p-4 space-y-3">
              <div className="flex items-center justify-between">
                <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Surge Cells</h2>
                <span className="text-[11px] font-mono text-[#646363]">{surge.length}</span>
              </div>
              {surge.length === 0 ? (
                <div className="text-xs text-[#646363] py-8 text-center border border-dashed border-[#646363]/40 rounded-lg">
                  No active surge cells.
                </div>
              ) : (
                <div className="space-y-2 max-h-[320px] overflow-y-auto pr-1">
                  {surge.map((cell, i) => (
                    <div key={cell.geohash || i} className="p-2.5 rounded-lg border border-[#646363]/40 flex items-center justify-between">
                      <div>
                        <div className="font-mono text-xs font-semibold">{cell.geohash}</div>
                        <div className="text-[10px] font-mono text-[#646363]">
                          ratio: {cell.ratio != null ? cell.ratio.toFixed(2) : '—'}
                        </div>
                      </div>
                      <div className="text-right space-y-1">
                        {cell.level && <StatusBadge value={cell.level} />}
                        {cell.multiplier != null && (
                          <div className="text-[10px] font-mono text-[#dfdfdf]">{cell.multiplier.toFixed(2)}×</div>
                        )}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>

          <div className="mono-card p-4 space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Delay Classifications</h2>
              <div className="flex gap-1">
                {['15m', '1h', '6h', '24h'].map((w) => (
                  <button
                    key={w}
                    onClick={() => setWindowParam(w)}
                    className={`px-2 py-0.5 rounded border text-[10px] font-mono cursor-pointer ${
                      windowParam === w ? 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf] font-semibold' : 'text-[#646363] border-[#646363]/40'
                    }`}
                  >
                    {w}
                  </button>
                ))}
              </div>
            </div>

            <div className="flex flex-wrap gap-2">
              {Object.keys(delays.summary).length === 0 ? (
                <span className="text-xs text-[#646363]">No delayed or at-risk orders in the {windowParam} window.</span>
              ) : (
                Object.entries(delays.summary).map(([reason, count]) => (
                  <span key={reason} className="inline-flex items-center gap-1.5 px-2.5 py-1 rounded border border-[#646363]/50 font-mono text-[11px]">
                    <span className="text-[#dfdfdf]">{reason}</span>
                    <span className="text-[#646363]">{count}</span>
                  </span>
                ))
              )}
            </div>
          </div>

          <div className="mono-card p-4 space-y-3">
            <div className="flex items-center justify-between">
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Orders</h2>
              <label className="flex items-center gap-2 text-[11px] font-mono text-[#646363] cursor-pointer select-none">
                <input
                  type="checkbox"
                  checked={lateOnly}
                  onChange={(e) => setLateOnly(e.target.checked)}
                  className="accent-[#dfdfdf]"
                />
                LATE ONLY
              </label>
            </div>

            <div className="overflow-x-auto">
              <table className="w-full text-left border-collapse font-mono text-xs">
                <thead>
                  <tr className="border-b border-[#646363]/40 text-[10px] uppercase text-[#646363]">
                    <th className="py-2 pr-3">Order ID</th>
                    <th className="py-2 pr-3">Status</th>
                    <th className="py-2 pr-3">Dispatch</th>
                    <th className="py-2 pr-3">Payment</th>
                    <th className="py-2 pr-3">Rider</th>
                    <th className="py-2 text-right">Action</th>
                  </tr>
                </thead>
                <tbody>
                  {orders.length === 0 ? (
                    <tr>
                      <td colSpan={6} className="py-6 text-center text-[#646363]">
                        No matching orders.
                      </td>
                    </tr>
                  ) : (
                    orders.map((o) => (
                      <tr key={o.id} className="border-b border-[#646363]/20 hover:bg-[#dfdfdf]/[0.03]">
                        <td className="py-2.5 pr-3">{o.id.slice(0, 8)}…</td>
                        <td className="py-2.5 pr-3"><StatusBadge value={o.status} /></td>
                        <td className="py-2.5 pr-3"><StatusBadge value={o.dispatch_status} /></td>
                        <td className="py-2.5 pr-3"><StatusBadge value={o.payment_status} /></td>
                        <td className="py-2.5 pr-3 text-[#646363]">{o.rider_id ? `${o.rider_id.slice(0, 8)}…` : '—'}</td>
                        <td className="py-2.5 text-right">
                          {o.status !== 'DELIVERED' && o.status !== 'CANCELLED' && (
                            <button
                              disabled={busyReassign === o.id}
                              onClick={() => handleReassign(o.id)}
                              className="mono-btn-secondary py-1 px-2 text-[10px]"
                            >
                              Reassign
                            </button>
                          )}
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>
        </>
      )}

      {/* CUSTOMERS DIRECTORY TAB */}
      {tab === 'customers' && (
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
          <div className="lg:col-span-5 space-y-2 max-h-[640px] overflow-y-auto pr-1">
            {customers.length === 0 ? (
              <div className="mono-card p-6 text-center text-xs text-[#646363]">No customers found.</div>
            ) : (
              customers.map((c) => {
                const active = selectedCustomerId === c.id;
                return (
                  <button
                    key={c.id}
                    onClick={() => setSelectedCustomerId(c.id)}
                    className={`w-full text-left mono-card p-3.5 cursor-pointer transition-colors ${
                      active ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.07]' : 'hover:border-[#646363]'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <div className="min-w-0">
                        <div className="text-sm font-semibold truncate">{c.display_name}</div>
                        <div className="text-[11px] font-mono text-[#646363] truncate">{c.email || c.id.slice(0, 12)}</div>
                      </div>
                      <span className="text-xs font-mono font-bold shrink-0">{c.total_orders} ord</span>
                    </div>
                  </button>
                );
              })
            )}
          </div>
          <div className="lg:col-span-7">
            {selectedCustomer ? (
              <div className="mono-card p-5 space-y-5">
                <div className="border-b border-[#646363]/30 pb-3">
                  <div className="flex items-center justify-between gap-2">
                    <h2 className="text-base font-bold">{selectedCustomer.display_name}</h2>
                    <StatusBadge value="CUSTOMER" solid />
                  </div>
                  <div className="text-xs font-mono text-[#646363] mt-1">
                    {selectedCustomer.email || '—'} · {selectedCustomer.id}
                  </div>
                </div>
                <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
                  <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Total Orders</div><div className="text-2xl font-mono font-bold mt-1">{selectedCustomer.total_orders}</div></div>
                  <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Active</div><div className="text-2xl font-mono font-bold mt-1">{selectedCustomer.active_orders}</div></div>
                  <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Delivered</div><div className="text-2xl font-mono font-bold mt-1">{selectedCustomer.delivered_orders}</div></div>
                  <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Cancelled</div><div className="text-2xl font-mono font-bold mt-1">{selectedCustomer.cancelled_orders}</div></div>
                  <div className="rounded-xl border border-[#dfdfdf] bg-[#dfdfdf] text-[#0c0c0c] p-3.5 col-span-2">
                    <div className="text-[10px] font-mono uppercase opacity-70">Total Spend</div>
                    <div className="text-2xl font-mono font-bold mt-1">₹{selectedCustomer.total_spent.toFixed(2)}</div>
                  </div>
                </div>
                <div className="text-[10px] font-mono text-[#646363]">
                  Joined: {new Date(selectedCustomer.created_at).toLocaleString()}
                </div>
              </div>
            ) : (
              <div className="mono-card p-10 text-center text-xs text-[#646363]">Select a customer to view profile summary.</div>
            )}
          </div>
        </div>
      )}

      {/* RESTAURANTS DIRECTORY TAB */}
      {tab === 'restaurants' && (
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
          <div className="lg:col-span-5 space-y-2 max-h-[640px] overflow-y-auto pr-1">
            {restaurants.length === 0 ? (
              <div className="mono-card p-6 text-center text-xs text-[#646363]">No restaurants found.</div>
            ) : (
              restaurants.map((r) => {
                const active = selectedRestaurantId === r.id;
                return (
                  <button
                    key={r.id}
                    onClick={() => setSelectedRestaurantId(r.id)}
                    className={`w-full text-left mono-card p-3.5 cursor-pointer transition-colors ${
                      active ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.07]' : 'hover:border-[#646363]'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <div className="min-w-0">
                        <div className="text-sm font-semibold truncate">{r.name}</div>
                        <div className="text-[10px] font-mono text-[#646363] mt-0.5">
                          {r.lat.toFixed(4)}, {r.lng.toFixed(4)} · {Math.round(r.prep_estimate_s / 60)}m prep
                        </div>
                      </div>
                      <StatusBadge value="LIVE" solid />
                    </div>
                  </button>
                );
              })
            )}
          </div>
          <div className="lg:col-span-7">
            {selectedRestaurant ? (
              <div className="mono-card p-5 space-y-5">
                <div className="border-b border-[#646363]/30 pb-3">
                  <div className="flex items-center justify-between gap-2">
                    <h2 className="text-base font-bold">{selectedRestaurant.name}</h2>
                    <StatusBadge value="RESTAURANT" solid />
                  </div>
                  <div className="text-xs font-mono text-[#646363] mt-1">
                    {selectedRestaurant.id} · {selectedRestaurant.lat.toFixed(5)}, {selectedRestaurant.lng.toFixed(5)}
                  </div>
                </div>
                {loadingRestSummary ? (
                  <div className="text-xs text-[#646363] py-6 text-center">Loading summary…</div>
                ) : selectedRestaurantSummary ? (
                  <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Total Orders</div><div className="text-2xl font-mono font-bold mt-1">{selectedRestaurantSummary.total_orders}</div><div className="text-[10px] font-mono text-[#646363]">{selectedRestaurantSummary.orders_24h} in 24h</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Active</div><div className="text-2xl font-mono font-bold mt-1">{selectedRestaurantSummary.active_orders}</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Delivered</div><div className="text-2xl font-mono font-bold mt-1">{selectedRestaurantSummary.delivered_orders}</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Returns / Cancelled</div><div className="text-2xl font-mono font-bold mt-1">{selectedRestaurantSummary.cancelled_orders}</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Revenue (24h)</div><div className="text-2xl font-mono font-bold mt-1">₹{selectedRestaurantSummary.revenue_24h.toFixed(0)}</div></div>
                    <div className="rounded-xl border border-[#dfdfdf] bg-[#dfdfdf] text-[#0c0c0c] p-3.5">
                      <div className="text-[10px] font-mono uppercase opacity-70">Total Revenue</div>
                      <div className="text-2xl font-mono font-bold mt-1">₹{selectedRestaurantSummary.total_revenue.toFixed(0)}</div>
                      <div className="text-[10px] font-mono opacity-70">₹{selectedRestaurantSummary.delivered_revenue.toFixed(0)} delivered</div>
                    </div>
                  </div>
                ) : (
                  <div className="text-xs text-[#646363]">Summary unavailable.</div>
                )}
              </div>
            ) : (
              <div className="mono-card p-10 text-center text-xs text-[#646363]">Select a restaurant to view profile summary.</div>
            )}
          </div>
        </div>
      )}

      {/* RIDERS DIRECTORY TAB */}
      {tab === 'riders' && (
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
          <div className="lg:col-span-5 space-y-2 max-h-[640px] overflow-y-auto pr-1">
            {riders.length === 0 ? (
              <div className="mono-card p-6 text-center text-xs text-[#646363]">No riders found.</div>
            ) : (
              riders.map((r) => {
                const active = selectedRiderId === r.id;
                return (
                  <button
                    key={r.id}
                    onClick={() => setSelectedRiderId(r.id)}
                    className={`w-full text-left mono-card p-3.5 cursor-pointer transition-colors ${
                      active ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.07]' : 'hover:border-[#646363]'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <div className="min-w-0">
                        <div className="font-mono text-xs font-semibold truncate">{r.id.slice(0, 12)}…</div>
                        <div className="text-[10px] font-mono text-[#646363] mt-0.5">
                          Load: {r.active_load}/{r.capacity} {r.lat != null && r.lng != null ? `· ${r.lat.toFixed(3)}, ${r.lng.toFixed(3)}` : ''}
                        </div>
                      </div>
                      <StatusBadge value={r.presence} />
                    </div>
                  </button>
                );
              })
            )}
          </div>
          <div className="lg:col-span-7">
            {selectedRider ? (
              <div className="mono-card p-5 space-y-5">
                <div className="border-b border-[#646363]/30 pb-3">
                  <div className="flex items-center justify-between gap-2">
                    <h2 className="font-mono text-sm font-bold">{selectedRider.id}</h2>
                    <StatusBadge value={selectedRider.presence} />
                  </div>
                  <div className="text-xs font-mono text-[#646363] mt-1">
                    Load: {selectedRider.active_load}/{selectedRider.capacity}
                    {selectedRider.last_seen_at ? ` · Last seen: ${new Date(selectedRider.last_seen_at).toLocaleTimeString()}` : ''}
                  </div>
                </div>
                {loadingRiderSummary ? (
                  <div className="text-xs text-[#646363] py-6 text-center">Loading summary…</div>
                ) : selectedRiderSummary ? (
                  <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Completed Rides</div><div className="text-2xl font-mono font-bold mt-1">{selectedRiderSummary.completed_rides}</div><div className="text-[10px] font-mono text-[#646363]">{selectedRiderSummary.rides_24h} in 24h</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Active Rides</div><div className="text-2xl font-mono font-bold mt-1">{selectedRiderSummary.active_rides}</div><div className="text-[10px] font-mono text-[#646363]">{selectedRiderSummary.cancelled_rides} cancelled</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Distance (24h)</div><div className="text-2xl font-mono font-bold mt-1">{fmtDist(selectedRiderSummary.distance_24h_m)}</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Total Distance</div><div className="text-2xl font-mono font-bold mt-1">{fmtDist(selectedRiderSummary.total_distance_m)}</div></div>
                    <div className="mono-card p-3.5"><div className="text-[10px] font-mono uppercase text-[#646363]">Earned (24h)</div><div className="text-2xl font-mono font-bold mt-1">₹{selectedRiderSummary.earnings_24h.toFixed(0)}</div></div>
                    <div className="rounded-xl border border-[#dfdfdf] bg-[#dfdfdf] text-[#0c0c0c] p-3.5">
                      <div className="text-[10px] font-mono uppercase opacity-70">Total Earned</div>
                      <div className="text-2xl font-mono font-bold mt-1">₹{selectedRiderSummary.total_earnings.toFixed(0)}</div>
                      <div className="text-[10px] font-mono opacity-70">₹{selectedRiderSummary.rate_per_km.toFixed(2)}/km</div>
                    </div>
                  </div>
                ) : (
                  <div className="text-xs text-[#646363]">Summary unavailable.</div>
                )}
              </div>
            ) : (
              <div className="mono-card p-10 text-center text-xs text-[#646363]">Select a rider to view profile summary.</div>
            )}
          </div>
        </div>
      )}
    </div>
  );
};
