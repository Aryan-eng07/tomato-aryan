import React, { useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { KeyRound, Sparkles, Trash2, UserPlus } from 'lucide-react';
import { authApi, evalApi } from '@/lib/api';
import { useAuth, roleHomePath } from '@/lib/auth';
import { useToast } from '@/components/Toast';
import { StatusBadge } from '@/components/StatusBadge';
import { UserRole } from '@/lib/types';

export const AuthPage: React.FC = () => {
  const { session, savedSessions, setSession, addSavedSession, switchSession, removeSavedSession, addSavedRestaurant } = useAuth();
  const { push, pushError } = useToast();
  const navigate = useNavigate();

  const [tab, setTab] = useState<'login' | 'register' | 'token'>('login');
  const [busy, setBusy] = useState(false);

  // Login state
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');

  // Register state
  const [role, setRole] = useState<Exclude<UserRole, 'ADMIN'>>('CUSTOMER');
  const [displayName, setDisplayName] = useState('');
  const [lat, setLat] = useState('12.9716');
  const [lng, setLng] = useState('77.5946');
  const [capacity, setCapacity] = useState('2');
  const [prepEst, setPrepEst] = useState('900');

  // Token paste state
  const [tokenInput, setTokenInput] = useState('');

  const handleLogin = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    try {
      const s = await authApi.login(email.trim(), password);
      setSession(s);
      push({ title: 'SIGNED IN', message: `${s.display_name} (${s.role})`, variant: 'highlight' });
      navigate(roleHomePath(s.role));
    } catch (err) {
      pushError(err);
    } finally {
      setBusy(false);
    }
  };

  const handleRegister = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    try {
      const s = await authApi.register({
        role,
        email: email.trim(),
        password,
        display_name: displayName.trim(),
        lat: Number(lat) || undefined,
        lng: Number(lng) || undefined,
        capacity: role === 'RIDER' ? Number(capacity) || 2 : undefined,
        prep_estimate_s: role === 'RESTAURANT' ? Number(prepEst) || 900 : undefined,
      });
      setSession(s);
      if (s.role === 'RESTAURANT') {
        addSavedRestaurant({ id: s.id, name: s.display_name, lat: Number(lat), lng: Number(lng) });
      }
      push({ title: 'ACCOUNT CREATED', message: `${s.display_name} (${s.role})`, variant: 'highlight' });
      navigate(roleHomePath(s.role));
    } catch (err) {
      pushError(err);
    } finally {
      setBusy(false);
    }
  };

  const handleVerifyToken = async (e: React.FormEvent) => {
    e.preventDefault();
    const raw = tokenInput.trim().replace(/^Bearer\s+/i, '');
    if (!raw) return;
    setBusy(true);
    try {
      const me = await authApi.me(raw);
      const s = { ...me, token: raw };
      setSession(s);
      push({ title: 'TOKEN VERIFIED', message: `${s.display_name} (${s.role})`, variant: 'highlight' });
      navigate(roleHomePath(s.role));
    } catch (err) {
      pushError(err);
    } finally {
      setBusy(false);
    }
  };

  const handleQuickEval = async () => {
    setBusy(true);
    try {
      const data = await evalApi.createActors({
        restaurants: 1,
        customers: 1,
        riders: 1,
        near: { lat: 12.9716, lng: 77.5946 },
        rider_capacity: 2,
      });
      const rest = data.restaurants[0];
      const cust = data.customers[0];
      const rider = data.riders[0];

      if (rest) {
        addSavedSession({ id: rest.id, role: 'RESTAURANT', display_name: `Eval Restaurant (${rest.id.slice(0, 6)})`, token: rest.token });
        addSavedRestaurant({ id: rest.id, name: `Eval Restaurant (${rest.id.slice(0, 6)})`, lat: rest.lat, lng: rest.lng });
      }
      if (rider) {
        addSavedSession({ id: rider.id, role: 'RIDER', display_name: `Eval Rider (${rider.id.slice(0, 6)})`, token: rider.token });
      }
      if (cust) {
        const custSession = { id: cust.id, role: 'CUSTOMER' as const, display_name: `Eval Customer (${cust.id.slice(0, 6)})`, token: cust.token };
        setSession(custSession);
      }
      push({
        title: 'EVAL SANDBOX READY',
        message: 'Created 1 Customer, 1 Restaurant, and 1 Rider session. Use the sidebar switcher to jump between roles.',
        variant: 'highlight',
      });
      navigate('/customer');
    } catch (err) {
      pushError(err, 'Eval endpoint unavailable (EVAL_ENDPOINTS_ENABLED=false?)');
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="max-w-4xl mx-auto space-y-6">
      <div className="border-b border-[#646363]/40 pb-4 flex flex-col sm:flex-row sm:items-end justify-between gap-3">
        <div>
          <h1 className="text-xl font-bold tracking-tight">Accounts &amp; Sessions</h1>
          <p className="text-xs text-[#646363] mt-1 font-mono">
            Sign in, register, paste a JWT, or spawn dev eval actors. Switch roles anytime from the sidebar.
          </p>
        </div>
        <button onClick={handleQuickEval} disabled={busy} className="mono-btn-primary shrink-0">
          <Sparkles className="w-3.5 h-3.5" />
          Quick Eval Setup
        </button>
      </div>

      <div className="grid grid-cols-1 lg:grid-cols-12 gap-6">
        {/* Left: Auth Forms */}
        <div className="lg:col-span-7 mono-card p-5 space-y-5">
          <div className="flex gap-1 p-1 rounded-lg border border-[#646363]/40 bg-[#0c0c0c]">
            {(
              [
                { id: 'login', label: 'Sign In' },
                { id: 'register', label: 'Register' },
                { id: 'token', label: 'Paste JWT' },
              ] as const
            ).map((t) => (
              <button
                key={t.id}
                type="button"
                onClick={() => setTab(t.id)}
                className={`flex-1 py-1.5 px-3 rounded-md text-xs font-medium cursor-pointer transition-colors ${
                  tab === t.id ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold' : 'text-[#646363] hover:text-[#dfdfdf]'
                }`}
              >
                {t.label}
              </button>
            ))}
          </div>

          {tab === 'login' && (
            <form onSubmit={handleLogin} className="space-y-4">
              <div>
                <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Email</label>
                <input
                  className="mono-input"
                  type="email"
                  required
                  value={email}
                  onChange={(e) => setEmail(e.target.value)}
                  placeholder="customer@tomato.local"
                />
              </div>
              <div>
                <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Password</label>
                <input
                  className="mono-input"
                  type="password"
                  required
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  placeholder="••••••••"
                />
              </div>
              <button type="submit" disabled={busy} className="mono-btn-primary w-full py-2.5">
                {busy ? 'Signing in...' : 'Sign In'}
              </button>
            </form>
          )}

          {tab === 'register' && (
            <form onSubmit={handleRegister} className="space-y-4">
              <div className="grid grid-cols-3 gap-2">
                {(['CUSTOMER', 'RESTAURANT', 'RIDER'] as const).map((r) => (
                  <button
                    key={r}
                    type="button"
                    onClick={() => setRole(r)}
                    className={`py-2 px-2 rounded-lg border text-[11px] font-mono font-semibold uppercase tracking-wider cursor-pointer transition-colors ${
                      role === r
                        ? 'bg-[#dfdfdf] text-[#0c0c0c] border-[#dfdfdf]'
                        : 'bg-transparent text-[#646363] border-[#646363]/50 hover:text-[#dfdfdf]'
                    }`}
                  >
                    {r}
                  </button>
                ))}
              </div>
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Display Name</label>
                  <input
                    className="mono-input"
                    required
                    value={displayName}
                    onChange={(e) => setDisplayName(e.target.value)}
                    placeholder="Indiranagar Kitchen"
                  />
                </div>
                <div>
                  <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Email</label>
                  <input
                    className="mono-input"
                    type="email"
                    required
                    value={email}
                    onChange={(e) => setEmail(e.target.value)}
                    placeholder="you@example.com"
                  />
                </div>
              </div>
              <div>
                <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Password (min 6 chars)</label>
                <input
                  className="mono-input"
                  type="password"
                  minLength={6}
                  required
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  placeholder="••••••••"
                />
              </div>
              <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
                <div>
                  <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Lat</label>
                  <input className="mono-input font-mono text-xs" value={lat} onChange={(e) => setLat(e.target.value)} />
                </div>
                <div>
                  <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Lng</label>
                  <input className="mono-input font-mono text-xs" value={lng} onChange={(e) => setLng(e.target.value)} />
                </div>
                {role === 'RIDER' && (
                  <div>
                    <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Capacity</label>
                    <input className="mono-input font-mono text-xs" type="number" min={1} max={10} value={capacity} onChange={(e) => setCapacity(e.target.value)} />
                  </div>
                )}
                {role === 'RESTAURANT' && (
                  <div>
                    <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Prep (s)</label>
                    <input className="mono-input font-mono text-xs" type="number" min={60} max={7200} value={prepEst} onChange={(e) => setPrepEst(e.target.value)} />
                  </div>
                )}
              </div>
              <button type="submit" disabled={busy} className="mono-btn-primary w-full py-2.5">
                <UserPlus className="w-3.5 h-3.5" />
                {busy ? 'Creating...' : `Register as ${role}`}
              </button>
            </form>
          )}

          {tab === 'token' && (
            <form onSubmit={handleVerifyToken} className="space-y-4">
              <div>
                <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">Bearer JWT</label>
                <textarea
                  className="mono-input font-mono text-xs min-h-[110px]"
                  required
                  value={tokenInput}
                  onChange={(e) => setTokenInput(e.target.value)}
                  placeholder="eyJhbGciOiJIUzI1NiIs..."
                />
              </div>
              <button type="submit" disabled={busy} className="mono-btn-primary w-full py-2.5">
                <KeyRound className="w-3.5 h-3.5" />
                {busy ? 'Verifying...' : 'Verify & Use Token'}
              </button>
            </form>
          )}
        </div>

        {/* Right: Saved Sessions */}
        <div className="lg:col-span-5 mono-card p-5 space-y-4">
          <div className="flex items-center justify-between">
            <h2 className="text-xs font-mono font-bold uppercase tracking-wider">Saved Sessions</h2>
            <span className="text-[11px] font-mono text-[#646363]">{savedSessions.length}</span>
          </div>
          {savedSessions.length === 0 ? (
            <div className="text-xs text-[#646363] py-8 text-center border border-dashed border-[#646363]/40 rounded-lg">
              No saved sessions yet.
              <br />
              Sign in or click <span className="text-[#dfdfdf]">Quick Eval Setup</span>.
            </div>
          ) : (
            <div className="space-y-2 max-h-[380px] overflow-y-auto pr-1">
              {savedSessions.map((s) => {
                const active = session?.id === s.id;
                return (
                  <div
                    key={s.id}
                    className={`p-3 rounded-lg border transition-colors ${
                      active ? 'border-[#dfdfdf] bg-[#dfdfdf]/[0.06]' : 'border-[#646363]/40 hover:border-[#646363]'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <button
                        type="button"
                        onClick={() => {
                          switchSession(s.id);
                          navigate(roleHomePath(s.role));
                        }}
                        className="text-left flex-1 min-w-0 cursor-pointer"
                      >
                        <div className="flex items-center gap-2">
                          <span className="text-xs font-semibold truncate">{s.display_name}</span>
                          {active && <span className="w-1.5 h-1.5 rounded-full bg-[#dfdfdf] shrink-0" />}
                        </div>
                        <div className="mt-1 flex items-center gap-2">
                          <StatusBadge value={s.role} />
                          <span className="text-[10px] font-mono text-[#646363] truncate">{s.id.slice(0, 12)}…</span>
                        </div>
                      </button>
                      <button
                        type="button"
                        onClick={() => removeSavedSession(s.id)}
                        className="text-[#646363] hover:text-[#dfdfdf] cursor-pointer p-1"
                        title="Remove session"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </button>
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>
    </div>
  );
};
