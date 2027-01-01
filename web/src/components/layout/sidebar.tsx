import {
  LogOut,
  Moon,
  PanelLeftClose,
  PanelLeftOpen,
  Sun,
} from 'lucide-react';

import { PAGES, type PageId } from '@/lib/navigation';
import type { ClusterOverview, User } from '@/lib/types';
import { cn } from '@/lib/utils';

interface SidebarProps {
  page: PageId;
  onNavigate: (page: PageId) => void;
  overview: ClusterOverview | null;
  wsConnected: boolean;
  theme: 'light' | 'dark';
  onToggleTheme: () => void;
  user: User | null;
  onLogout: () => void;
  collapsed?: boolean;
  onToggleCollapse?: () => void;
}

function getUserInitials(name: string): string {
  const parts = name.trim().split(/[\s._-]+/).filter(Boolean);
  if (parts.length === 0) return 'AD';
  if (parts.length === 1) return parts[0].slice(0, 2).toUpperCase();
  return `${parts[0][0]}${parts[1][0]}`.toUpperCase();
}

export function Sidebar({
  page,
  onNavigate,
  overview,
  wsConnected,
  theme,
  onToggleTheme,
  user,
  onLogout,
  collapsed = false,
  onToggleCollapse,
}: SidebarProps) {
  const counts: Partial<Record<PageId, string | number>> = {
    sandboxes:
      overview && overview.sandboxes_total > 0
        ? `${overview.sandboxes_running}/${overview.sandboxes_total}`
        : undefined,
    nodes:
      overview && overview.nodes_total > 0
        ? `${overview.nodes_ready}/${overview.nodes_total}`
        : undefined,
    networks:
      overview && overview.networks_total > 0 ? overview.networks_total : undefined,
    volumes:
      overview && overview.volumes_total > 0 ? overview.volumes_total : undefined,
    jobs:
      overview && overview.jobs_active > 0 ? overview.jobs_active : undefined,
    artifacts:
      overview && (overview.artifacts_total > 0 || overview.migrations_active > 0)
        ? overview.migrations_active > 0
          ? `${overview.migrations_active} active`
          : overview.artifacts_total
        : undefined,
  };

  const displayName = user?.name || user?.username || 'Administrator';
  const roleLabel = user?.role || 'admin';
  const initials = getUserInitials(displayName);

  return (
    <div
      className={cn(
        'flex h-full flex-col justify-between bg-background text-foreground select-none py-4',
        collapsed ? 'px-2' : 'px-3.5',
      )}
    >
      <div className="space-y-4 overflow-y-auto">
        <div
          className={cn(
            'flex items-center border-b border-border pb-3',
            collapsed ? 'justify-center' : 'justify-between px-0.5',
          )}
        >
          {!collapsed && (
            <button
              type="button"
              onClick={() => onNavigate('sandboxes')}
              className="flex items-center gap-2 text-left focus:outline-none"
            >
              <svg
                viewBox="0 0 32 32"
                className="h-6 w-6 shrink-0 text-foreground"
                fill="none"
                stroke="currentColor"
                strokeWidth="2"
                aria-hidden="true"
              >
                <polygon points="16,4 27,10.5 27,21.5 16,28 5,21.5 5,10.5" />
                <polyline points="5,10.5 16,17 27,10.5" />
                <line x1="16" y1="17" x2="16" y2="28" />
              </svg>
              <span className="font-display text-[20px] font-medium tracking-tight text-foreground leading-none">
                Compute
              </span>
            </button>
          )}

          {onToggleCollapse ? (
            <button
              type="button"
              onClick={onToggleCollapse}
              title={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
              aria-label={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
              className="flex h-7 w-7 items-center justify-center rounded-md border border-transparent text-muted-foreground hover:border-border hover:bg-muted/50 hover:text-foreground transition-colors"
            >
              {collapsed ? (
                <PanelLeftOpen className="h-4 w-4" />
              ) : (
                <PanelLeftClose className="h-4 w-4" />
              )}
            </button>
          ) : null}
        </div>

        <nav className="space-y-0.5" aria-label="Main Navigation">
          {PAGES.map((item) => {
            const Icon = item.icon;
            const active = item.id === page;
            const count = counts[item.id];
            return (
              <button
                key={item.id}
                type="button"
                onClick={() => onNavigate(item.id)}
                title={collapsed ? item.label : undefined}
                aria-label={item.label}
                aria-current={active ? 'page' : undefined}
                className={cn(
                  'flex h-8 w-full items-center rounded-md text-[13px] font-normal transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring',
                  collapsed ? 'justify-center px-1' : 'justify-between px-2.5',
                  active
                    ? 'bg-secondary text-foreground font-medium'
                    : 'text-muted-foreground hover:bg-muted/50 hover:text-foreground',
                )}
              >
                <span
                  className={cn(
                    'flex items-center truncate',
                    collapsed ? 'justify-center' : 'gap-2.5',
                  )}
                >
                  <Icon
                    className={cn(
                      'h-4 w-4 shrink-0',
                      active ? 'text-foreground' : 'text-muted-foreground',
                    )}
                  />
                  {!collapsed && <span className="truncate">{item.label}</span>}
                </span>
                {!collapsed && count !== undefined && (
                  <span
                    className={cn(
                      'font-mono text-[11px] tabular',
                      active ? 'text-foreground/90' : 'text-muted-foreground',
                    )}
                  >
                    {count}
                  </span>
                )}
              </button>
            );
          })}
        </nav>
      </div>

      <div className="mt-3 space-y-2 border-t border-border pt-3">
        {!collapsed && (
          <div className="flex items-center justify-between px-1 text-[11px] text-muted-foreground">
            <span className="flex items-center gap-1.5">
              <span
                className={cn(
                  'h-1.5 w-1.5 rounded-full',
                  wsConnected ? 'bg-emerald-500' : 'bg-amber-500',
                )}
              />
              {wsConnected ? 'Live watch' : 'Polling'}
            </span>
            <span className="font-mono text-[10px]">
              rv:{overview?.resource_version ?? 0}
            </span>
          </div>
        )}

        {collapsed ? (
          <div className="flex flex-col items-center gap-1.5">
            <div
              title={`${displayName} (${roleLabel})`}
              className="flex h-8 w-8 items-center justify-center rounded-md border border-border bg-muted/40 font-mono text-[11px] font-medium text-foreground"
            >
              {initials}
            </div>
            <button
              type="button"
              onClick={onToggleTheme}
              aria-label="Toggle theme"
              className="flex h-7 w-7 items-center justify-center rounded-md border border-border bg-background text-muted-foreground hover:text-foreground transition-colors"
            >
              {theme === 'dark' ? (
                <Sun className="h-3.5 w-3.5" />
              ) : (
                <Moon className="h-3.5 w-3.5" />
              )}
            </button>
            <button
              type="button"
              onClick={onLogout}
              aria-label="Sign out"
              className="flex h-7 w-7 items-center justify-center rounded-md border border-border bg-background text-muted-foreground hover:text-destructive transition-colors"
            >
              <LogOut className="h-3.5 w-3.5" />
            </button>
          </div>
        ) : (
          <div className="rounded-md border border-border bg-muted/30 p-2.5 space-y-2.5">
            <div className="flex items-center gap-2.5 min-w-0">
              <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md border border-border bg-background font-mono text-[11px] font-medium text-foreground">
                {initials}
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex items-center gap-1.5 min-w-0">
                  <span className="truncate text-[12.5px] font-medium text-foreground">
                    {displayName}
                  </span>
                  <span className="shrink-0 rounded border border-border bg-background px-1 py-0.5 font-mono text-[9.5px] uppercase text-muted-foreground">
                    {roleLabel}
                  </span>
                </div>
                <div className="truncate font-mono text-[10.5px] text-muted-foreground">
                  {user?.email || user?.username || 'signed in'}
                </div>
              </div>
            </div>

            <div className="flex items-center justify-between gap-1 border-t border-border pt-2">
              <button
                type="button"
                onClick={onToggleTheme}
                aria-label="Toggle theme"
                className="flex h-7 w-7 items-center justify-center rounded-md border border-border bg-background text-muted-foreground hover:text-foreground transition-colors"
              >
                {theme === 'dark' ? (
                  <Sun className="h-3.5 w-3.5" />
                ) : (
                  <Moon className="h-3.5 w-3.5" />
                )}
              </button>
              <button
                type="button"
                onClick={onLogout}
                aria-label="Sign out"
                className="flex h-7 items-center gap-1 rounded-md border border-border bg-background px-2 text-[11px] text-muted-foreground hover:text-destructive transition-colors"
              >
                <LogOut className="h-3 w-3" />
                <span>Sign out</span>
              </button>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
