import React, { useEffect, useRef } from 'react';
import L from 'leaflet';

export interface MapMarker {
  id: string;
  lat: number;
  lng: number;
  label?: string;
  kind: 'pickup' | 'dropoff' | 'rider' | 'rider-offline' | 'target';
}

interface MapViewProps {
  center?: [number, number];
  zoom?: number;
  markers?: MapMarker[];
  polyline?: Array<[number, number]>;
  onPick?: (lat: number, lng: number) => void;
  className?: string;
  fitBounds?: boolean;
}

function makeDivIcon(kind: MapMarker['kind'], label?: string): L.DivIcon {
  const short = label ? `<span style="font-size:9px;font-weight:700;letter-spacing:0.04em;white-space:nowrap;">${label}</span>` : '';
  if (kind === 'pickup') {
    return L.divIcon({
      className: '',
      html: `<div style="display:flex;align-items:center;gap:4px;transform:translate(-6px,-6px);">
        <span style="width:12px;height:12px;background:#dfdfdf;border:2px solid #0c0c0c;display:inline-block;"></span>
        ${short ? `<span style="background:#0c0c0c;color:#dfdfdf;border:1px solid #dfdfdf;padding:1px 4px;border-radius:3px;">${short}</span>` : ''}
      </div>`,
      iconSize: [12, 12],
      iconAnchor: [6, 6],
    });
  }
  if (kind === 'dropoff' || kind === 'target') {
    return L.divIcon({
      className: '',
      html: `<div style="display:flex;align-items:center;gap:4px;transform:translate(-7px,-7px);">
        <span style="width:14px;height:14px;border-radius:9999px;background:#0c0c0c;border:2px solid #dfdfdf;display:inline-block;"></span>
        ${short ? `<span style="background:#0c0c0c;color:#dfdfdf;border:1px solid #646363;padding:1px 4px;border-radius:3px;">${short}</span>` : ''}
      </div>`,
      iconSize: [14, 14],
      iconAnchor: [7, 7],
    });
  }
  if (kind === 'rider-offline') {
    return L.divIcon({
      className: '',
      html: `<div style="display:flex;align-items:center;gap:4px;transform:translate(-5px,-5px);">
        <span style="width:10px;height:10px;border-radius:9999px;background:#646363;border:2px solid #0c0c0c;display:inline-block;"></span>
        ${short ? `<span style="background:#0c0c0c;color:#646363;border:1px solid #646363;padding:1px 4px;border-radius:3px;">${short}</span>` : ''}
      </div>`,
      iconSize: [10, 10],
      iconAnchor: [5, 5],
    });
  }
  return L.divIcon({
    className: '',
    html: `<div style="display:flex;align-items:center;gap:4px;transform:translate(-7px,-7px);">
      <span style="width:14px;height:14px;border-radius:9999px;background:#dfdfdf;border:2px solid #0c0c0c;box-shadow:0 0 0 2px #dfdfdf55;display:inline-block;"></span>
      ${short ? `<span style="background:#dfdfdf;color:#0c0c0c;padding:1px 4px;border-radius:3px;">${short}</span>` : ''}
    </div>`,
    iconSize: [14, 14],
    iconAnchor: [7, 7],
  });
}

export const MapView: React.FC<MapViewProps> = ({
  center = [12.9716, 77.5946],
  zoom = 13,
  markers = [],
  polyline,
  onPick,
  className = 'h-[360px] w-full',
  fitBounds = true,
}) => {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const mapRef = useRef<L.Map | null>(null);
  const layerRef = useRef<L.LayerGroup | null>(null);
  const onPickRef = useRef(onPick);
  const hasFittedRef = useRef(false);
  onPickRef.current = onPick;

  useEffect(() => {
    if (!containerRef.current || mapRef.current) return;
    const map = L.map(containerRef.current, {
      center,
      zoom,
      zoomControl: true,
      attributionControl: true,
    });
    L.tileLayer('https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png', {
      attribution: '© OSM',
      maxZoom: 19,
    }).addTo(map);
    const layer = L.layerGroup().addTo(map);
    map.on('click', (e: L.LeafletMouseEvent) => {
      onPickRef.current?.(Number(e.latlng.lat.toFixed(6)), Number(e.latlng.lng.toFixed(6)));
    });
    mapRef.current = map;
    layerRef.current = layer;

    const timer = setTimeout(() => map.invalidateSize(), 120);
    return () => {
      clearTimeout(timer);
      map.remove();
      mapRef.current = null;
      layerRef.current = null;
      hasFittedRef.current = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    const map = mapRef.current;
    const layer = layerRef.current;
    if (!map || !layer) return;

    layer.clearLayers();

    const boundsPts: Array<[number, number]> = [];
    for (const m of markers) {
      if (!Number.isFinite(m.lat) || !Number.isFinite(m.lng)) continue;
      const marker = L.marker([m.lat, m.lng], { icon: makeDivIcon(m.kind, m.label) });
      if (m.label) {
        marker.bindPopup(`<div style="font-family:monospace;font-size:11px;">${m.label}<br/>${m.lat.toFixed(5)}, ${m.lng.toFixed(5)}</div>`);
      }
      marker.addTo(layer);
      boundsPts.push([m.lat, m.lng]);
    }

    if (polyline && polyline.length >= 2) {
      L.polyline(polyline, {
        color: '#dfdfdf',
        weight: 2,
        opacity: 0.75,
        dashArray: '5, 5',
      }).addTo(layer);
      for (const p of polyline) boundsPts.push(p);
    }

    if (fitBounds && boundsPts.length >= 2 && !hasFittedRef.current) {
      map.fitBounds(L.latLngBounds(boundsPts), { padding: [36, 36], maxZoom: 15 });
      hasFittedRef.current = true;
    }
  }, [markers, polyline, fitBounds]);

  useEffect(() => {
    hasFittedRef.current = false;
  }, [markers.length]);

  return (
    <div
      ref={containerRef}
      className={`tomato-map rounded-lg border border-[#646363]/40 overflow-hidden ${onPick ? 'cursor-crosshair' : ''} ${className}`}
    />
  );
};
