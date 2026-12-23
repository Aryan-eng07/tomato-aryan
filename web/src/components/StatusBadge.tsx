import React from 'react';

interface StatusBadgeProps {
  value: string;
  solid?: boolean;
  className?: string;
}

export const StatusBadge: React.FC<StatusBadgeProps> = ({ value, solid, className = '' }) => {
  const upper = value.toUpperCase();
  const isSolid =
    solid ||
    upper === 'DELIVERED' ||
    upper === 'ASSIGNED' ||
    upper === 'ONLINE' ||
    upper === 'PAID' ||
    upper === 'OK' ||
    upper === 'LIVE';
  const isStrongOutline =
    upper === 'READY' ||
    upper === 'PICKED_UP' ||
    upper === 'ACCEPTED' ||
    upper === 'OFFERED' ||
    upper === 'HIGH';
  const isMuted = upper === 'CANCELLED' || upper === 'OFFLINE' || upper === 'NOT_STARTED' || upper === 'CLOSED';

  let styleClass = 'bg-transparent text-[#dfdfdf] border-[#646363]/70';
  if (isSolid) {
    styleClass = 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf]';
  } else if (isStrongOutline) {
    styleClass = 'bg-[#dfdfdf]/10 text-[#dfdfdf] border-[#dfdfdf]/60';
  } else if (isMuted) {
    styleClass = 'bg-transparent text-[#646363] border-[#646363]/40';
  }

  return (
    <span
      className={`inline-flex items-center px-2 py-0.5 rounded border text-[10px] font-mono font-semibold tracking-wider uppercase whitespace-nowrap ${styleClass} ${className}`}
    >
      {upper}
    </span>
  );
};
