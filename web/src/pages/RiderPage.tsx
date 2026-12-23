import React, { useCallback, useEffect, useState } from 'react';
import { Navigation, RefreshCw, Send } from 'lucide-react';
import { ordersApi, ridersApi } from '@/lib/api';
import { useAuth } from '@/lib/auth';
import { useSSEStream } from '@/lib/sse';
import { MapView } from '@/components/MapView';
import { StatusBadge } from '@/components/StatusBadge';
import { useToast } from '@/components/Toast';
import { OfferDTO, OrderDTO } from '@/lib/types';

export const RiderPage: React.FC = () => {
  const { session } = useAuth();
  const { push, pushError } = useToast();

  const [offers, setOffers] = useState<OfferDTO[]>([]);
  const [deliveries, setDeliveries] = useState<OrderDTO[]>([]);
  const [busyOfferId, setBusyOfferId] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(Date.now());

  // GPS simulator state
  const [coords, setCoords] = useState({ lat: 12.9716, lng: 77.5946 });
  const [speedMps, setSpeedMps] = useState('8.5');
  const [pingResult, setPingResult] = useState<string | null>(null);
  const [autoPing, setAutoPing] = useState(false);

  const token = session?.token || null;
  const riderId = session?.role === 'RIDER' ? session.id : null;

  useEffect(() => {
    const id = setInterval(() => setNowMs(Date.now()), 500);
    return () => clearInterval(id);
  }, []);

  const fetchAll = useCallback(async () => {
    if (!token || !riderId) return;
    try {
      const [off, ord] = await Promise.all([
        ridersApi.listOffers(token, riderId),
        ordersApi.listMine(token, undefined, 50),
      ]);
      setOffers(off);
      setDeliveries(ord);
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
      } else {
        await ridersApi.rejectOffer(token, riderId, offerId);
        push({ title: 'OFFER REJECTED', message: offerId.slice(0, 8), variant: 'default' });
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
                  return (
                    <div key={off.offer_id} className="rounded-lg border border-[#dfdfdf]/60 p-3.5 space-y-3">
                      <div className="flex items-center justify-between">
                        <span className="font-mono text-xs font-bold">ORDER {off.order_id.slice(0, 8)}…</span>
                        <span className="font-mono text-xs font-bold">{remSec}s</span>
                      </div>
                      <div className="h-1 w-full bg-[#646363]/30 rounded-full overflow-hidden">
                        <div className="h-full bg-[#dfdfdf] transition-all duration-300" style={{ width: `${pct}%` }} />
                      </div>
                      <div className="flex items-center gap-2 flex-wrap text-[10px] font-mono text-[#646363]">
                        <span>{off.pickup_distance_m}m pickup</span>
                        <span>·</span>
                        <span>Round {off.round}</span>
                        {off.surge_level && <StatusBadge value={off.surge_level} />}
                        {off.batch_with_order_id && <StatusBadge value="BATCH" />}
                      </div>
                      <div className="grid grid-cols-2 gap-2">
                        <button
                          disabled={busy || remSec === 0}
                          onClick={() => handleOfferAction(off.offer_id, 'accept')}
                          className="mono-btn-primary py-1.5"
                        >
                          Accept
                        </button>
                        <button
                          disabled={busy}
                          onClick={() => handleOfferAction(off.offer_id, 'reject')}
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
                {deliveries.map((o) => (
                  <div key={o.id} className="rounded-lg border border-[#646363]/40 p-3 space-y-2.5">
                    <div className="flex items-center justify-between">
                      <span className="font-mono text-xs font-semibold">{o.id.slice(0, 8)}…</span>
                      <StatusBadge value={o.status} />
                    </div>
                    <div className="flex gap-2">
                      {o.status === 'READY' && (
                        <button onClick={() => handleDeliveryStatus(o.id, 'PICKED_UP')} className="mono-btn-primary flex-1 py-1.5 text-[11px]">
                          Mark Picked Up
                        </button>
                      )}
                      {o.status === 'PICKED_UP' && (
                        <button onClick={() => handleDeliveryStatus(o.id, 'DELIVERED')} className="mono-btn-primary flex-1 py-1.5 text-[11px]">
                          Mark Delivered
                        </button>
                      )}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>

        {/* Right: GPS Ping Simulator */}
        <div className="lg:col-span-7 mono-card p-4 space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2">
              <Navigation className="w-4 h-4 text-[#dfdfdf]" />
              <h2 className="text-xs font-mono font-bold uppercase tracking-wider">GPS Ping Simulator</h2>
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
            markers={[{ id: 'me', lat: coords.lat, lng: coords.lng, label: 'YOU', kind: 'rider' }]}
            onPick={(lat, lng) => {
              setCoords({ lat, lng });
              sendPing(lat, lng);
            }}
            fitBounds={false}
            className="h-[360px] w-full"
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
