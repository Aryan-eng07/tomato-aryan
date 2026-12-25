import React, { useEffect, useState } from 'react';
import { NavLink, useNavigate } from 'react-router-dom';
import {
  Activity,
  Bike,
  ChefHat,
  ExternalLink,
  LogOut,
  PanelLeftClose,
  PanelLeftOpen,
  Settings,
  ShoppingBag,
  Users,
  X,
} from 'lucide-react';
import { useAuth, roleHomePath } from '@/lib/auth';
import { apiUrl, getApiBaseUrl, healthApi, setApiBaseUrl } from '@/lib/api';
import { getCookie, setCookie } from '@/lib/cookies';
import { ReadyResponse } from '@/lib/types';
import { useToast } from '@/components/Toast';

const SIDEBAR_COOKIE = 'tomato_sidebar_collapsed';

export const Layout: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const { session, savedSessions, switchSession, logout } = useAuth();
  const { pushError } = useToast();
  const navigate = useNavigate();
  const [ready, setReady] = useState<ReadyResponse | null>(null);
  const [readyErr, setReadyErr] = useState(false);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [baseUrlInput, setBaseUrlInput] = useState(() => getApiBaseUrl());
  const [collapsed, setCollapsed] = useState<boolean>(() => getCookie(SIDEBAR_COOKIE) === '1');

  const signOut = async () => {
    try {
      await logout();
    } catch (err) {
      pushError(err);
    }
    navigate('/auth');
  };

  useEffect(() => {
    setCookie(SIDEBAR_COOKIE, collapsed ? '1' : '0');
  }, [collapsed]);

  useEffect(() => {
    let active = true;
    const probe = async () => {
      try {
        const res = await healthApi.readyz();
        if (active) {
          setReady(res);
          setReadyErr(false);
        }
      } catch {
        if (active) {
          setReady(null);
          setReadyErr(true);
        }
      }
    };
    probe();
    const id = setInterval(probe, 15000);
    return () => {
      active = false;
      clearInterval(id);
    };
  }, []);

  const navItems = [
    { to: '/customer', label: 'Customer', icon: ShoppingBag },
    { to: '/restaurant', label: 'Restaurant', icon: ChefHat },
    { to: '/rider', label: 'Rider', icon: Bike },
    { to: '/admin', label: 'Admin Ops', icon: Activity },
    { to: '/auth', label: 'Accounts', icon: Users },
  ];

  const handleSaveBaseUrl = (e: React.FormEvent) => {
    e.preventDefault();
    setApiBaseUrl(baseUrlInput);
    setSettingsOpen(false);
    window.location.reload();
  };

  return (
    <div className="min-h-screen bg-[#0c0c0c] text-[#dfdfdf] flex flex-col lg:flex-row">
      {/* Sidebar */}
      <aside
        className={`w-full shrink-0 border-b lg:border-b-0 lg:border-r border-[#646363]/40 flex flex-col justify-between bg-[#0c0c0c] transition-all duration-200 ${
          collapsed ? 'lg:w-16' : 'lg:w-64'
        }`}
      >
        <div>
          <div
            className={`px-3 py-4 border-b border-[#646363]/40 flex items-center ${
              collapsed ? 'lg:justify-center lg:gap-1' : 'justify-between lg:px-4'
            }`}
          >
            <NavLink to="/" className={`flex items-center gap-2.5 min-w-0 ${collapsed ? 'lg:hidden' : ''}`}>
              <span className="w-2.5 h-2.5 rounded-full bg-[#dfdfdf] shrink-0" />
              <span className="font-mono text-sm font-bold tracking-[0.18em] uppercase text-[#dfdfdf] truncate">
                TOMATO LIVE
              </span>
            </NavLink>
            <div className="flex items-center gap-1">
              <button
                onClick={() => setSettingsOpen(true)}
                className={`p-1.5 rounded border border-transparent hover:border-[#646363] text-[#646363] hover:text-[#dfdfdf] cursor-pointer ${
                  collapsed ? 'lg:hidden' : ''
                }`}
                title="API Settings"
              >
                <Settings className="w-4 h-4" />
              </button>
              <button
                onClick={() => setCollapsed((c) => !c)}
                className="hidden lg:inline-flex p-1.5 rounded border border-transparent hover:border-[#646363] text-[#646363] hover:text-[#dfdfdf] cursor-pointer"
                title={collapsed ? 'Expand sidebar' : 'Minimize sidebar'}
                aria-label={collapsed ? 'Expand sidebar' : 'Minimize sidebar'}
              >
                {collapsed ? <PanelLeftOpen className="w-4 h-4" /> : <PanelLeftClose className="w-4 h-4" />}
              </button>
            </div>
          </div>

          <nav className={`p-2 lg:p-3 flex lg:flex-col gap-1 overflow-x-auto ${collapsed ? 'lg:items-center' : ''}`}>
            {navItems.map(({ to, label, icon: Icon }) => (
              <NavLink
                key={to}
                to={to}
                title={label}
                className={({ isActive }) =>
                  `flex items-center gap-2.5 rounded-lg text-xs font-medium tracking-wide transition-colors whitespace-nowrap ${
                    collapsed ? 'px-3 py-2 lg:p-2.5 lg:justify-center' : 'px-3 py-2'
                  } ${
                    isActive
                      ? 'bg-[#dfdfdf] text-[#0c0c0c] font-semibold'
                      : 'text-[#dfdfdf]/80 hover:text-[#dfdfdf] hover:bg-[#dfdfdf]/[0.06]'
                  }`
                }
              >
                <Icon className="w-4 h-4 shrink-0" />
                <span className={collapsed ? 'lg:hidden' : ''}>{label}</span>
              </NavLink>
            ))}
          </nav>
        </div>

        {/* Bottom panel */}
        <div className="p-3 border-t border-[#646363]/40 space-y-3 hidden lg:block">
          {collapsed ? (
            <div className="flex flex-col items-center gap-2">
              <button
                onClick={() => setSettingsOpen(true)}
                className="p-2 rounded border border-transparent hover:border-[#646363] text-[#646363] hover:text-[#dfdfdf] cursor-pointer"
                title="API Settings"
              >
                <Settings className="w-4 h-4" />
              </button>
              <span
                className={`w-2.5 h-2.5 rounded-full ${
                  ready?.ready ? 'bg-[#dfdfdf]' : 'border border-[#646363] bg-transparent'
                }`}
                title={ready?.ready ? 'API READY' : readyErr ? 'API OFFLINE' : 'CHECKING'}
              />
              {session && (
                <button
                  onClick={() => {
                    void signOut();
                  }}
                  className="p-2 text-[#646363] hover:text-[#dfdfdf] cursor-pointer"
                  title={`Sign out (${session.display_name})`}
                >
                  <LogOut className="w-4 h-4" />
                </button>
              )}
            </div>
          ) : (
            <>
              {/* Health */}
              <div className="flex items-center justify-between px-2.5 py-2 rounded-lg border border-[#646363]/30 text-[11px] font-mono">
                <div className="flex items-center gap-2">
                  <span
                    className={`w-2 h-2 rounded-full ${
                      ready?.ready ? 'bg-[#dfdfdf]' : 'border border-[#646363] bg-transparent'
                    }`}
                  />
                  <span className={ready?.ready ? 'text-[#dfdfdf]' : 'text-[#646363]'}>
                    {ready?.ready ? 'API READY' : readyErr ? 'API OFFLINE' : 'CHECKING'}
                  </span>
                </div>
                <a
                  href={apiUrl('/docs')}
                  target="_blank"
                  rel="noreferrer"
                  className="text-[#646363] hover:text-[#dfdfdf] inline-flex items-center gap-1"
                  title="OpenAPI Docs"
                >
                  DOCS
                  <ExternalLink className="w-3 h-3" />
                </a>
              </div>

              {/* Active session */}
              {session ? (
                <div className="px-2.5 py-2.5 rounded-lg border border-[#646363]/40 space-y-2">
                  <div className="flex items-start justify-between gap-2">
                    <div className="min-w-0">
                      <div className="text-xs font-semibold truncate">{session.display_name}</div>
                      <div className="text-[10px] font-mono text-[#646363] uppercase tracking-wider mt-0.5">
                        {session.role}
                      </div>
                    </div>
                    <button
                      onClick={() => {
                        void signOut();
                      }}
                      className="text-[#646363] hover:text-[#dfdfdf] cursor-pointer p-1"
                      title="Sign out"
                    >
                      <LogOut className="w-3.5 h-3.5" />
                    </button>
                  </div>
                  {savedSessions.length > 1 && (
                    <select
                      value={session.id}
                      onChange={(e) => {
                        const next = savedSessions.find((s) => s.id === e.target.value);
                        if (next) {
                          switchSession(next.id);
                          navigate(roleHomePath(next.role));
                        }
                      }}
                      className="w-full bg-[#0c0c0c] border border-[#646363]/50 rounded px-2 py-1 text-[11px] font-mono text-[#dfdfdf] outline-none focus:border-[#dfdfdf]"
                    >
                      {savedSessions.map((s) => (
                        <option key={s.id} value={s.id}>
                          [{s.role}] {s.display_name}
                        </option>
                      ))}
                    </select>
                  )}
                </div>
              ) : (
                <button
                  onClick={() => navigate('/auth')}
                  className="mono-btn-primary w-full"
                >
                  Sign In
                </button>
              )}
            </>
          )}
        </div>
      </aside>

      {/* Main Content */}
      <main className="flex-1 min-w-0 overflow-y-auto">
        <div className="max-w-7xl mx-auto p-4 sm:p-6">{children}</div>
      </main>

      {/* API Base URL Modal */}
      {settingsOpen && (
        <div className="fixed inset-0 z-[9998] bg-[#0c0c0c]/85 flex items-center justify-center p-4">
          <form onSubmit={handleSaveBaseUrl} className="mono-card bg-[#0c0c0c] w-full max-w-md p-5 space-y-4">
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-mono font-bold uppercase tracking-wider">API Endpoint</h3>
              <button
                type="button"
                onClick={() => setSettingsOpen(false)}
                className="text-[#646363] hover:text-[#dfdfdf] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <p className="text-xs text-[#646363]">
              Leave empty to use the Vite dev proxy (<code className="text-[#dfdfdf]">http://localhost:8080</code>), or enter a deployed backend URL.
            </p>
            <div>
              <label className="block text-[11px] font-mono uppercase tracking-wider text-[#646363] mb-1">
                Base URL
              </label>
              <input
                className="mono-input font-mono text-xs"
                value={baseUrlInput}
                onChange={(e) => setBaseUrlInput(e.target.value)}
                placeholder="https://tomato-live-rz4a.onrender.com"
              />
            </div>
            <div className="flex items-center justify-end gap-2">
              <button
                type="button"
                onClick={() => {
                  setBaseUrlInput('');
                  setApiBaseUrl('');
                  setSettingsOpen(false);
                  window.location.reload();
                }}
                className="mono-btn-secondary"
              >
                Reset
              </button>
              <button type="submit" className="mono-btn-primary">
                Save & Reload
              </button>
            </div>
          </form>
        </div>
      )}
    </div>
  );
};
