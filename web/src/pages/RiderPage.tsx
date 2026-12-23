import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { MapPin, Navigation, RefreshCw, Send } from 'lucide-react';
import { ordersApi, ridersApi } from '@/lib/api';
import { useAuth } from '@/lib/auth';
import { getCookieJSON, setCookieJSON } from '@/lib/cookies';
import { useSSEStream } from '@/lib/sse';
import { MapMarker, MapView } from '@/components/MapView';
import { StatusBadge } from '@/components/StatusBadge';
import { useToast } from '@/components/Toast';
import { GeoPoint, OfferDTO, OrderDTO, RiderEarningsSummaryDTO } from '@/lib/types';

const ROAD_FACTOR = 1.3;
const AVG_SPEED_MPS = (20.0 * 1000.0) / 3600.0; // 20 km/h urban average

function roadDistanceM(a: GeoPoint, b: GeoPoint): number {
  const R = 6371000;
  const lat1 = (a.lat * Math.PI) / 180;
  const lat2 = (b.lat * Math.PI) / 180;
  const dLat = ((b.lat - a.lat) * Math.PI) / 180;
  const dLng = ((b.lng - a.lng) * Math.PI) / 180;
  const sLat = Math.sin(dLat / 2);
  const sLng = Math.sin(dLng / 2);
  const h = Math.min(1, sLat * sLat + Math.cos(lat1) * Math.cos(lat2) * sLng * sLng);
  return Math.round(2 * R * Math.asin(Math.sqrt(h)) * ROAD_FACTOR);
}

function fmtDist(meters?: number): string {
  if (meters == null || !Number.isFinite(meters)) return '—';
  if (meters >= 1000) return `${(meters / 1000).toFixed(2)} km`;
  return `${Math.round(meters)} m`;
}

function fmtETA(seconds?: number): string {
  if (seconds == null || !Number.isFinite(seconds)) return '—';
  const s = Math.max(0, Math.round(seconds));
  const m = Math.floor(s / 60);
  const r = s % 60;
  if (m === 0) return `${r}s`;
  if (r === 0 || m >= 10) return `${m} min`;
  return `${m}m ${r}s`;
}

export const RiderPage: React.FC = () => {
  const { session } = useAuth();
  const { push, pushError } = useToast();

  const [offers, setOffers] = useState<OfferDTO[]>([]);
  const [deliveries, setDeliveries] = useState<OrderDTO[]>([]);
  const [summary, setSummary] = useState<RiderEarningsSummaryDTO | null>(null);
  const [focusedOfferId, setFocusedOfferId] = useState<string | null>(null);
  const [focusedOrderId, setFocusedOrderId] = useState<string | null>(null);
  const [busyOfferId, setBusyOfferId] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(Date.now());

  // GPS simulator state (persisted in cookie)
  const riderPrefs = getCookieJSON<{ lat?: number; lng?: number; speedMps?: string; autoPing?: boolean }>('tomato_rider_prefs', {});
  const [coords, setCoords] = useState({ lat: riderPrefs.lat ?? 12.9716, lng: riderPrefs.lng ?? 77.5946 });
  const [speedMps, setSpeedMps] = useState(riderPrefs.speedMps ?? '8.5');
  const [pingResult, setPingResult] = useState<string | null>(null);
  const [autoPing, setAutoPing] = useState(riderPrefs.autoPing ?? false);

  useEffect(() => {
    setCookieJSON('tomato_rider_prefs', { lat: coords.lat, lng: coords.lng, speedMps, autoPing });
  }, [coords.lat, coords.lng, speedMps, autoPing]);

  const token = session?.token || null;
  const riderId = session?.role === 'RIDER' ? session.id : null;

  useEffect(() => {
    const id = setInterval(() => setNowMs(Date.now()), 500);
    return () => clearInterval(id);
  }, []);

  const fetchAll = useCallback(async () => {
    if (!token || !riderId) return;
    try {
      const [off, ord, sum] = await Promise.all([
        ridersApi.listOffers(token, riderId),
        ordersApi.listMine(token, undefined, 50),
        ridersApi.summary(token, riderId).catch(() => null),
      ]);
      setOffers(off);
      setDeliveries(ord);
      if (sum) setSummary(sum);
    } catch (err) {
      pushError(err);
    }
  }, [token, riderId, pushError]);

  useEffect(() => {
    fetchAll();
  }, [fetchAll]);

  const sseState = useSSEStream(
    riderId && token ? `/api/riders/${encodeURIComponent(riderId)}/stream` : null,
    token,
    {
      offers: (data) => {
        const d = data as { offers?: OfferDTO[] };
        if (Array.isArray(d?.offers)) setOffers(d.offers);
      },
      offer: () => {
        fetchAll();
      },
    }
  );

  const sendPing = useCallback(
    async (lat = coords.lat, lng = coords.lng) => {
      if (!token || !riderId) return;
      try {
        const res = await ridersApi.sendLocation(token, riderId, {
          lat,
          lng,
          speed_mps: Number(speedMps) || 8,
          accuracy_m: 10,
          ts: new Date().toISOString(),
        });
        setPingResult(JSON.stringify(res));
      } catch (err) {
        pushError(err);
      }
    },
    [token, riderId, coords.lat, coords.lng, speedMps, pushError]
  );

  useEffect(() => {
    if (!autoPing || !token || !riderId) return;
    const id = setInterval(() => {
      sendPing(coords.lat, coords.lng);
    }, 3000);
    return () => clearInterval(id);
  }, [autoPing, token, riderId, coords.lat, coords.lng, sendPing]);

  const handleOfferAction = async (offerId: string, action: 'accept' | 'reject') => {
    if (!token || !riderId) return;
    setBusyOfferId(offerId);
    try {
      if (action === 'accept') {
        const res = await ridersApi.acceptOffer(token, riderId, offerId);
        push({ title: 'OFFER ACCEPTED', message: `Assigned order ${res.order_id.slice(0, 8)}`, variant: 'highlight' });
        setFocusedOrderId(res.order_id);
        setFocusedOfferId(null);
      } else {
        await ridersApi.rejectOffer(token, riderId, offerId);
        push({ title: 'OFFER REJECTED', message: offerId.slice(0, 8), variant: 'default' });
        if (focusedOfferId === offerId) setFocusedOfferId(null);
      }
      await fetchAll();
    } catch (err) {
      pushError(err);
      fetchAll();
    } finally {
      setBusyOfferId(null);
    }
  };

  const handleDeliveryStatus = async (orderId: string, status: string) => {
    if (!token) return;
    try {
      await ordersApi.updateStatus(token, orderId, status);
      push({ title: `ORDER ${status}`, message: orderId.slice(0, 8), variant: 'highlight' });
      await fetchAll();
    } catch (err) {
      pushError(err);
    }
  };

  const activeOffer = useMemo(
    () => offers.find((o) => o.offer_id === focusedOfferId) || offers[0] || null,
    [offers, focusedOfferId]
  );

  const activeOrder = useMemo(
    () =>
      deliveries.find((o) => o.id === focusedOrderId) ||
      deliveries.find((o) => o.status === 'READY' || o.status === 'PICKED_UP') ||
      null,
    [deliveries, focusedOrderId]
  );

  const { mapMarkers, routePolyline } = useMemo(() => {
    const markers: MapMarker[] = [{ id: 'me', lat: coords.lat, lng: coords.lng, label: 'YOU', kind: 'rider' }];
    let polyline: Array<[number, number]> | undefined;

    if (activeOffer && activeOffer.pickup && activeOffer.dropoff) {
      markers.push({
        id: 'offer-pickup',
        lat: activeOffer.pickup.lat,
        lng: activeOffer.pickup.lng,
        label: activeOffer.restaurant_name ? `PICKUP: ${activeOffer.restaurant_name}` : 'PICKUP',
        kind: 'pickup',
      });
      markers.push({
        id: 'offer-dropoff',
        lat: activeOffer.dropoff.lat,
        lng: activeOffer.dropoff.lng,
        label: 'CUSTOMER',
        kind: 'dropoff',
      });
      polyline = [
        [coords.lat, coords.lng],
        [activeOffer.pickup.lat, activeOffer.pickup.lng],
        [activeOffer.dropoff.lat, activeOffer.dropoff.lng],
      ];
    } else if (activeOrder) {
      if (activeOrder.status === 'READY') {
        markers.push({
          id: 'ord-pickup',
          lat: activeOrder.pickup.lat,
          lng: activeOrder.pickup.lng,
          label: 'RESTAURANT',
          kind: 'pickup',
        });
        polyline = [
          [coords.lat, coords.lng],
          [activeOrder.pickup.lat, activeOrder.pickup.lng],
        ];
      } else if (activeOrder.status === 'PICKED_UP') {
        markers.push({
          id: 'ord-dropoff',
          lat: activeOrder.dropoff.lat,
          lng: activeOrder.dropoff.lng,
          label: 'CUSTOMER',
          kind: 'dropoff',
        });
        polyline = [
          [coords.lat, coords.lng],
          [activeOrder.dropoff.lat, activeOrder.dropoff.lng],
        ];
      }
    }

    return { mapMarkers: markers, routePolyline: polyline };
  }, [coords, activeOffer, activeOrder]);

  if (!session || session.role !== 'RIDER') {
    return (
      <div className="mono-card p-8 text-center space-y-3">
        <div className="text-sm font-mono uppercase tracking-wider">Rider Session Required</div>
        <p className="text-xs text-[#646363]">
          Sign in or switch to a <span className="text-[#dfdfdf]">RIDER</span> account from the Accounts page.
        </p>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <div className="border-b border-[#646363]/40 pb-4 flex flex-col sm:flex-row sm:items-end justify-between gap-3">
        <div>
          <h1 className="text-xl font-bold tracking-tight">Rider Dispatch &amp; GPS</h1>
          <p className="text-xs text-[#646363] mt-1 font-mono">
            {session.display_name} · Stream: <StatusBadge value={sseState} className="ml-1" />
          </p>
        </div>
        <button onClick={fetchAll} className="mono-btn-secondary">
          <RefreshCw className="w-3.5 h-3.5" />
          Refresh
        </button>
      </div>

      {/* Rider Earnings & Distance Summary */}
      {summary && (
        <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-3">
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Completed Rides</div>
            <div className="text-xl font-mono font-bold">{summary.completed_rides}</div>
            <div className="text-[10px] font-mono text-[#646363]">{summary.rides_24h} in 24h</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Active Rides</div>
            <div className="text-xl font-mono font-bold">{summary.active_rides}</div>
            <div className="text-[10px] font-mono text-[#646363]">{summary.cancelled_rides} cancelled</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Distance (24h)</div>
            <div className="text-xl font-mono font-bold">{fmtDist(summary.distance_24h_m)}</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Total Distance</div>
            <div className="text-xl font-mono font-bold">{fmtDist(summary.total_distance_m)}</div>
          </div>
          <div className="mono-card p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase text-[#646363]">Earned (24h)</div>
            <div className="text-xl font-mono font-bold">₹{summary.earnings_24h.toFixed(0)}</div>
          </div>
          <div className="rounded-xl border border-[#dfdfdf] bg-[#dfdfdf] text-[#0c0c0c] p-3.5 space-y-1">
            <div className="text-[10px] font-mono uppercase opacity-70">Total Earned</div>
            <div className="text-xl font-mono font-bold">₹{summary.total_earnings.toFixed(0)}</div>
            <div className="text-[10px] font-mono opacity-70">₹{summary.rate_per_km.toFixed(2)}/km</div>
          </div>
        </div>
      )}

      <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
        {/* Left: Offers & Deliveries */}
        <div className="lg:col-span-5 space-y-5">
          <div className="mono-card p-4 space-y-3">
            <div className="flex items-center justify-between">
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Pending Offers</h2>
              <span className="text-[11px] font-mono text-[#646363]">{offers.length}</span>
            </div>

            {offers.length === 0 ? (
              <div className="text-xs text-[#646363] py-6 text-center border border-dashed border-[#646363]/40 rounded-lg">
                No pending offers. Send a GPS ping to come <span className="text-[#dfdfdf]">ONLINE</span>.
              </div>
            ) : (
              <div className="space-y-3">
                {offers.map((off) => {
                  const expMs = new Date(off.expires_at).getTime();
                  const remSec = Math.max(0, Math.ceil((expMs - nowMs) / 1000));
                  const pct = Math.min(100, Math.max(0, (remSec / 30) * 100));
                  const busy = busyOfferId === off.offer_id;
                  const focused = activeOffer?.offer_id === off.offer_id;
                  return (
                    <div
                      key={off.offer_id}
                      onClick={() => setFocusedOfferId(off.offer_id)}
                      className={`rounded-lg border p-3.5 space-y-3 cursor-pointer transition-colors ${
                        focused ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.05]' : 'border-[#646363]/60'
                      }`}
                    >
                      <div className="flex items-center justify-between">
                        <div className="flex items-center gap-2">
                          <span className="font-mono text-xs font-bold">ORDER {off.order_id.slice(0, 8)}…</span>
                          {off.surge_level && <StatusBadge value={off.surge_level} />}
                          {off.batch_with_order_id && <StatusBadge value="BATCH" />}
                        </div>
                        <span className="font-mono text-xs font-bold">{remSec}s</span>
                      </div>

                      <div className="h-1 w-full bg-[#646363]/30 rounded-full overflow-hidden">
                        <div className="h-full bg-[#dfdfdf] transition-all duration-300" style={{ width: `${pct}%` }} />
                      </div>

                      {/* Leg 1: Pickup */}
                      <div className="rounded border border-[#646363]/40 p-2.5 space-y-1 text-[11px] font-mono">
                        <div className="flex items-center justify-between text-[#dfdfdf]">
                          <span className="inline-flex items-center gap-1 font-semibold">
                            <MapPin className="w-3 h-3" /> PICKUP{off.restaurant_name ? ` · ${off.restaurant_name}` : ''}
                          </span>
                          <span>{fmtDist(off.pickup_distance_m)}</span>
                        </div>
                        <div className="flex items-center justify-between text-[10px] text-[#646363]">
                          <span>{off.pickup ? `${off.pickup.lat.toFixed(5)}, ${off.pickup.lng.toFixed(5)}` : '—'}</span>
                          <span>ETA {fmtETA(off.pickup_eta_s)}</span>
                        </div>
                      </div>

                      {/* Leg 2: Delivery */}
                      <div className="rounded border border-[#646363]/40 p-2.5 space-y-1 text-[11px] font-mono">
                        <div className="flex items-center justify-between text-[#dfdfdf]">
                          <span className="inline-flex items-center gap-1 font-semibold">
                            <Navigation className="w-3 h-3" /> DELIVERY · Customer
                          </span>
                          <span>{fmtDist(off.delivery_distance_m)}</span>
                        </div>
                        <div className="flex items-center justify-between text-[10px] text-[#646363]">
                          <span>{off.dropoff ? `${off.dropoff.lat.toFixed(5)}, ${off.dropoff.lng.toFixed(5)}` : '—'}</span>
                          <span>ETA {fmtETA(off.delivery_eta_s)}</span>
                        </div>
                      </div>

                      {/* Totals + Dynamic Price */}
                      <div className="grid grid-cols-3 gap-2 pt-1 text-center font-mono">
                        <div className="rounded border border-[#646363]/40 py-2 px-1">
                          <div className="text-[9px] text-[#646363] uppercase">Total Dist</div>
                          <div className="text-xs font-bold mt-0.5">{fmtDist(off.total_distance_m)}</div>
                        </div>
                        <div className="rounded border border-[#646363]/40 py-2 px-1">
                          <div className="text-[9px] text-[#646363] uppercase">Total ETA</div>
                          <div className="text-xs font-bold mt-0.5">{fmtETA(off.total_eta_s)}</div>
                        </div>
                        <div className="rounded border border-[#dfdfdf] bg-[#dfdfdf] text-[#0c0c0c] py-2 px-1">
                          <div className="text-[9px] opacity-70 uppercase">Payout</div>
                          <div className="text-xs font-bold mt-0.5">
                            ₹{(off.delivery_price ?? 0).toFixed(2)}
                          </div>
                        </div>
                      </div>
                      {off.rate_per_km != null && (
                        <div className="text-[10px] font-mono text-[#646363] text-right">
                          Rate: ₹{off.rate_per_km.toFixed(2)}/km · Round {off.round}
                        </div>
                      )}

                      <div className="grid grid-cols-2 gap-2">
                        <button
                          disabled={busy || remSec === 0}
                          onClick={(e) => {
                            e.stopPropagation();
                            handleOfferAction(off.offer_id, 'accept');
                          }}
                          className="mono-btn-primary py-1.5"
                        >
                          Accept
                        </button>
                        <button
                          disabled={busy}
                          onClick={(e) => {
                            e.stopPropagation();
                            handleOfferAction(off.offer_id, 'reject');
                          }}
                          className="mono-btn-secondary py-1.5"
                        >
                          Reject
                        </button>
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </div>

          {/* Assigned deliveries */}
          <div className="mono-card p-4 space-y-3">
            <div className="flex items-center justify-between">
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Assigned Orders</h2>
              <span className="text-[11px] font-mono text-[#646363]">{deliveries.length}</span>
            </div>
            {deliveries.length === 0 ? (
              <div className="text-xs text-[#646363] py-6 text-center border border-dashed border-[#646363]/40 rounded-lg">
                No active deliveries.
              </div>
            ) : (
              <div className="space-y-2.5">
                {deliveries.map((o) => {
                  const isPickup = o.status === 'READY';
                  const isDelivery = o.status === 'PICKED_UP';
                  const target = isPickup ? o.pickup : isDelivery ? o.dropoff : null;
                  const distM = target ? roadDistanceM(coords, target) : null;
                  const etaS = distM != null ? Math.round(distM / AVG_SPEED_MPS + (isDelivery ? 60 : 0)) : null;
                  const focused = activeOrder?.id === o.id;

                  return (
                    <div
                      key={o.id}
                      onClick={() => setFocusedOrderId(o.id)}
                      className={`rounded-lg border p-3 space-y-2.5 cursor-pointer transition-colors ${
                        focused ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.05]' : 'border-[#646363]/40'
                      }`}
                    >
                      <div className="flex items-center justify-between">
                        <span className="font-mono text-xs font-semibold">{o.id.slice(0, 8)}…</span>
                        <StatusBadge value={o.status} />
                      </div>

                      {target && (
                        <div className="rounded border border-[#646363]/40 p-2 text-[11px] font-mono space-y-1">
                          <div className="flex items-center justify-between text-[#dfdfdf]">
                            <span className="font-semibold">
                              {isPickup ? 'PICKUP · Restaurant' : 'DELIVERY · Customer'}
                            </span>
                            <span>{fmtDist(distM ?? undefined)}</span>
                          </div>
                          <div className="flex items-center justify-between text-[10px] text-[#646363]">
                            <span>{target.lat.toFixed(5)}, {target.lng.toFixed(5)}</span>
                            <span>ETA {fmtETA(etaS ?? undefined)}</span>
                          </div>
                        </div>
                      )}

                      <div className="flex gap-2">
                        {isPickup && (
                          <button
                            onClick={(e) => {
                              e.stopPropagation();
                              handleDeliveryStatus(o.id, 'PICKED_UP');
                            }}
                            className="mono-btn-primary flex-1 py-1.5 text-[11px]"
                          >
                            Mark Picked Up
                          </button>
                        )}
                        {isDelivery && (
                          <button
                            onClick={(e) => {
                              e.stopPropagation();
                              handleDeliveryStatus(o.id, 'DELIVERED');
                            }}
                            className="mono-btn-primary flex-1 py-1.5 text-[11px]"
                          >
                            Mark Delivered
                          </button>
                        )}
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        </div>

        {/* Right: Route Map & GPS Ping Simulator */}
        <div className="lg:col-span-7 mono-card p-4 space-y-4 h-fit">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2">
              <Navigation className="w-4 h-4 text-[#dfdfdf]" />
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Route Map &amp; GPS Ping</h2>
            </div>
            <label className="flex items-center gap-2 text-[11px] font-mono text-[#646363] cursor-pointer select-none">
              <input
                type="checkbox"
                checked={autoPing}
                onChange={(e) => setAutoPing(e.target.checked)}
                className="accent-[#dfdfdf]"
              />
              HEARTBEAT (3s)
            </label>
          </div>

          <MapView
            center={[coords.lat, coords.lng]}
            markers={mapMarkers}
            polyline={routePolyline}
            onPick={(lat, lng) => {
              setCoords({ lat, lng });
              sendPing(lat, lng);
            }}
            fitBounds={true}
            className="h-[380px] w-full"
          />

          <div className="grid grid-cols-1 sm:grid-cols-4 gap-3 items-end">
            <div>
              <label className="block text-[10px] font-mono uppercase text-[#646363] mb-1">Lat</label>
              <input
                className="mono-input font-mono text-xs"
                value={coords.lat}
                onChange={(e) => setCoords((c) => ({ ...c, lat: Number(e.target.value) }))}
              />
            </div>
            <div>
              <label className="block text-[10px] font-mono uppercase text-[#646363] mb-1">Lng</label>
              <input
                className="mono-input font-mono text-xs"
                value={coords.lng}
                onChange={(e) => setCoords((c) => ({ ...c, lng: Number(e.target.value) }))}
              />
            </div>
            <div>
              <label className="block text-[10px] font-mono uppercase text-[#646363] mb-1">Speed (m/s)</label>
              <input className="mono-input font-mono text-xs" value={speedMps} onChange={(e) => setSpeedMps(e.target.value)} />
            </div>
            <button onClick={() => sendPing()} className="mono-btn-primary py-2">
              <Send className="w-3.5 h-3.5" />
              Send Ping
            </button>
          </div>

          {pingResult && (
            <pre className="p-2.5 rounded-lg border border-[#646363]/30 bg-[#0c0c0c] text-[10px] font-mono text-[#dfdfdf]/80 overflow-x-auto">
              {pingResult}
            </pre>
          )}
        </div>
      </div>
    </div>
  );
};
