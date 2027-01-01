import { useCallback, useEffect, useState } from 'react';
import { Loader2, Menu } from 'lucide-react';
import { toast } from 'sonner';

import { Sheet, SheetContent } from '@/components/ui/sheet';
import { Toaster } from '@/components/ui/sonner';
import { TooltipProvider } from '@/components/ui/tooltip';
import { Sidebar } from '@/components/layout/sidebar';
import { useCluster } from '@/hooks/use-cluster';
import { api, getStoredToken, onUnauthorized } from '@/lib/api';
import { PAGES, resolvePageId, type PageId } from '@/lib/navigation';
import type { User } from '@/lib/types';
import { cn } from '@/lib/utils';
import { AccessPage } from '@/pages/access';
import { ArtifactsPage } from '@/pages/artifacts';
import { AuthPage } from '@/pages/auth';
import { IngressPage } from '@/pages/ingress';
import { JobsPage } from '@/pages/jobs';
import { NetworksPage } from '@/pages/networks';
import { NodesPage } from '@/pages/nodes';
import { SandboxesPage } from '@/pages/sandboxes';
import { VolumesPage } from '@/pages/volumes';

type Theme = 'light' | 'dark';

function initialTheme(): Theme {
  try {
    const stored = window.localStorage.getItem('compute-theme');
    if (stored === 'light' || stored === 'dark') return stored;
  } catch {
    // ignore
  }
  return 'dark';
}

function initialPage(): PageId {
  return resolvePageId(window.location.hash);
}

export default function App() {
  const [theme, setTheme] = useState<Theme>(initialTheme);
  const [page, setPage] = useState<PageId>(initialPage);
  const [mobileNavOpen, setMobileNavOpen] = useState(false);
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);

  const [authChecked, setAuthChecked] = useState(false);
  const [authUser, setAuthUser] = useState<User | null>(null);

  const isAuthenticated = authChecked && authUser !== null;
  const cluster = useCluster({
    enabled: isAuthenticated,
    isAdmin: authUser?.role === 'admin',
  });
  const currentPage = PAGES.find((item) => item.id === page) ?? PAGES[0];

  useEffect(() => {
    return onUnauthorized(() => {
      api.clearAuth();
      setAuthUser(null);
      window.location.hash = '#/login';
    });
  }, []);

  useEffect(() => {
    let cancelled = false;
    const token = getStoredToken();
    if (!token) {
      setAuthChecked(true);
      return;
    }
    void api
      .me()
      .then((user) => {
        if (!cancelled) setAuthUser(user);
      })
      .catch(() => {
        if (!cancelled) {
          api.clearAuth();
          setAuthUser(null);
        }
      })
      .finally(() => {
        if (!cancelled) setAuthChecked(true);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    document.documentElement.classList.toggle('dark', theme === 'dark');
    try {
      window.localStorage.setItem('compute-theme', theme);
    } catch {
      // ignore
    }
    document
      .querySelector('meta[name="theme-color"]')
      ?.setAttribute('content', theme === 'dark' ? '#0a0a0b' : '#fafaf9');
  }, [theme]);

  useEffect(() => {
    document.title = isAuthenticated
      ? `Compute — ${currentPage.label}`
      : 'Compute — Sign In';
  }, [isAuthenticated, currentPage.label]);

  useEffect(() => {
    const onHashChange = () => {
      const hash = window.location.hash.replace(/^#\/?/, '').split('?')[0].toLowerCase();
      if (hash === 'login') return;
      setPage(resolvePageId(hash));
    };
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, []);

  const navigate = useCallback((next: PageId) => {
    setPage(next);
    setMobileNavOpen(false);
    window.location.hash = `#/${next}`;
  }, []);

  const handleLogout = useCallback(() => {
    api.clearAuth();
    setAuthUser(null);
    window.location.hash = '#/login';
    toast.info('Signed out');
  }, []);

  if (!authChecked) {
    return (
      <TooltipProvider delayDuration={250}>
        <div className="min-h-screen bg-background text-foreground flex flex-col items-center justify-center gap-3">
          <div className="flex items-center gap-2">
            <svg
              viewBox="0 0 32 32"
              className="h-6 w-6 text-foreground"
              fill="none"
              stroke="currentColor"
              strokeWidth="2"
              aria-hidden="true"
            >
              <polygon points="16,4 27,10.5 27,21.5 16,28 5,21.5 5,10.5" />
              <polyline points="5,10.5 16,17 27,10.5" />
              <line x1="16" y1="17" x2="16" y2="28" />
            </svg>
            <span className="font-display text-xl font-medium tracking-tight">
              Compute
            </span>
          </div>
          <div className="flex items-center gap-2 text-xs text-muted-foreground font-mono">
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
            <span>Verifying session…</span>
          </div>
        </div>
        <Toaster theme={theme} />
      </TooltipProvider>
    );
  }

  if (!authUser) {
    return (
      <TooltipProvider delayDuration={250}>
        <AuthPage
          theme={theme}
          onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
          onAuthenticated={(user) => {
            setAuthUser(user);
            setMobileNavOpen(false);
            const next = resolvePageId(window.location.hash);
            setPage(next);
            window.location.hash = `#/${next}`;
          }}
        />
        <Toaster theme={theme} />
      </TooltipProvider>
    );
  }

  const pageContent = (() => {
    switch (page) {
      case 'sandboxes':
        return (
          <SandboxesPage
            overview={cluster.overview}
            sandboxes={cluster.sandboxes}
            networks={cluster.networks}
            volumes={cluster.volumes}
            loading={cluster.loading}
            error={cluster.error}
            onRefresh={cluster.refresh}
          />
        );
      case 'nodes':
        return (
          <NodesPage
            nodes={cluster.nodes}
            loading={cluster.loading}
            onRefresh={cluster.refresh}
          />
        );
      case 'networks':
        return (
          <NetworksPage
            networks={cluster.networks}
            loading={cluster.loading}
            onRefresh={cluster.refresh}
          />
        );
      case 'volumes':
        return (
          <VolumesPage
            volumes={cluster.volumes}
            loading={cluster.loading}
            onRefresh={cluster.refresh}
          />
        );
      case 'jobs':
        return (
          <JobsPage
            jobs={cluster.jobs}
            loading={cluster.loading}
            onRefresh={cluster.refresh}
          />
        );
      case 'artifacts':
        return (
          <ArtifactsPage
            artifacts={cluster.artifacts}
            migrations={cluster.migrations}
            sandboxes={cluster.sandboxes}
            nodes={cluster.nodes}
            loading={cluster.loading}
            onRefresh={cluster.refresh}
          />
        );
      case 'ingress':
        return (
          <IngressPage
            ingressRoutes={cluster.ingressRoutes}
            portForwards={cluster.portForwards}
            sandboxes={cluster.sandboxes}
            onRefresh={cluster.refresh}
          />
        );
      case 'access':
        return <AccessPage />;
      default:
        return null;
    }
  })();

  return (
    <TooltipProvider delayDuration={250}>
      <div className="min-h-screen bg-background text-foreground flex flex-col">
        <aside
          className={cn(
            'fixed inset-y-0 left-0 z-40 hidden border-r border-border transition-all duration-150 lg:block',
            sidebarCollapsed ? 'w-16' : 'w-56',
          )}
        >
          <Sidebar
            page={page}
            onNavigate={navigate}
            overview={cluster.overview}
            wsConnected={cluster.wsConnected}
            theme={theme}
            onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
            user={authUser}
            onLogout={handleLogout}
            collapsed={sidebarCollapsed}
            onToggleCollapse={() => setSidebarCollapsed((c) => !c)}
          />
        </aside>

        <Sheet open={mobileNavOpen} onOpenChange={setMobileNavOpen}>
          <SheetContent side="left" className="w-56 p-0 border-r border-border">
            <Sidebar
              page={page}
              onNavigate={navigate}
              overview={cluster.overview}
              wsConnected={cluster.wsConnected}
              theme={theme}
              onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
              user={authUser}
              onLogout={handleLogout}
            />
          </SheetContent>
        </Sheet>

        <div
          className={cn(
            'flex min-h-screen flex-1 flex-col transition-all duration-150',
            sidebarCollapsed ? 'lg:pl-16' : 'lg:pl-56',
          )}
        >
          <header className="sticky top-0 z-30 flex h-12 items-center justify-between border-b border-border bg-background/95 px-4 backdrop-blur lg:hidden">
            <button
              type="button"
              onClick={() => setMobileNavOpen(true)}
              aria-label="Open navigation"
              className="flex h-8 w-8 items-center justify-center rounded-md border border-border text-foreground"
            >
              <Menu className="h-4 w-4" />
            </button>
            <span className="font-display text-sm font-medium">{currentPage.label}</span>
            <div className="w-8" />
          </header>

          <main className="mx-auto w-full max-w-7xl flex-1 p-4 md:p-6">
            {pageContent}
          </main>
        </div>
      </div>
      <Toaster theme={theme} />
    </TooltipProvider>
  );
}
