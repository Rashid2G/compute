import { useEffect, useState } from 'react';
import {
  AlertTriangle,
  Globe,
  Loader2,
  ShieldAlert,
  ShieldCheck,
} from 'lucide-react';
import { toast } from 'sonner';

import { api } from '@/lib/api';
import type { TailscaleStatusResponse } from '@/lib/types';
import { cn } from '@/lib/utils';

interface TailscaleServePanelProps {
  status: TailscaleStatusResponse | null;
  loading?: boolean;
  onStatusChange: (next: TailscaleStatusResponse) => void;
  onSelectURL?: (url: string) => void;
  selectedURL?: string;
  listenAddr?: string;
  loopbackOnly?: boolean;
  compact?: boolean;
}

function extractListenPort(listenAddr?: string): string {
  const raw = (listenAddr || '').trim();
  if (!raw || raw.startsWith('unix://')) return '18080';
  const idx = raw.lastIndexOf(':');
  if (idx >= 0 && idx < raw.length - 1) {
    return raw.slice(idx + 1);
  }
  return '18080';
}

export function resolveTailscaleDirectScheme(opts?: {
  protocol?: string;
  serveTarget?: string;
  tlsEnabled?: boolean;
}): 'http' | 'https' {
  if (opts?.tlsEnabled) return 'https';
  if (opts?.serveTarget?.trim().toLowerCase().startsWith('https://')) {
    return 'https';
  }
  const proto =
    opts?.protocol ??
    (typeof window !== 'undefined' ? window.location?.protocol : 'http:');
  return proto === 'https:' ? 'https' : 'http';
}

export function TailscaleServePanel({
  status,
  loading = false,
  onStatusChange,
  onSelectURL,
  selectedURL,
  listenAddr,
  loopbackOnly = false,
  compact = false,
}: TailscaleServePanelProps) {
  const [portInput, setPortInput] = useState('443');
  const [toggling, setToggling] = useState(false);

  useEffect(() => {
    if (status?.serve_port && status.serve_port > 0) {
      setPortInput(String(status.serve_port));
    }
  }, [status?.serve_port]);

  const available = Boolean(status?.available);
  const running = Boolean(status?.running);
  const serveActive = Boolean(status?.serve_active);
  const securityBlocked = Boolean(status?.security_block_reason);
  const canToggle =
    !loading &&
    !toggling &&
    available &&
    running &&
    (serveActive || !securityBlocked);

  async function handleToggle(nextEnabled: boolean, overridePort?: number) {
    const parsedPort =
      overridePort !== undefined
        ? overridePort
        : Math.max(0, Math.min(65535, Math.round(Number(portInput) || 443)));

    setToggling(true);
    try {
      const updated = await api.setTailscaleServe({
        enabled: nextEnabled,
        port: parsedPort || 443,
      });
      onStatusChange(updated);
      if (nextEnabled && updated.serve_url) {
        onSelectURL?.(updated.serve_url);
        toast.success(`Tailscale Serve active at ${updated.serve_url}`);
      } else if (!nextEnabled) {
        toast.success('Tailscale Serve disabled');
      }
    } catch (err) {
      toast.error(
        err instanceof Error ? err.message : 'Failed to toggle Tailscale Serve',
      );
    } finally {
      setToggling(false);
    }
  }

  const port = extractListenPort(listenAddr);
  const directScheme = resolveTailscaleDirectScheme({
    serveTarget: status?.serve_target,
  });
  const tsIPURL = status?.tailscale_ip
    ? `${directScheme}://${status.tailscale_ip}:${port}`
    : '';
  const tsDomainDirectURL =
    status?.dns_name && !loopbackOnly
      ? `${directScheme}://${status.dns_name}:${port}`
      : '';
  const normalizedSelected = (selectedURL || '').trim().replace(/\/+$/, '');
  const normalizedServeURL = (status?.serve_url || '')
    .trim()
    .replace(/\/+$/, '');

  return (
    <div
      className={cn(
        'border border-border bg-muted/20 space-y-2.5',
        compact ? 'p-3 text-[11.5px]' : 'p-4 text-[12px]',
      )}
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 min-w-0">
          <Globe className="h-3.5 w-3.5 text-primary shrink-0" />
          <span className="font-medium text-foreground">
            Tailscale Serve (Private Tailnet HTTPS)
          </span>
          {loading ? (
            <span className="border border-border bg-background px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
              CHECKING...
            </span>
          ) : serveActive ? (
            <span className="inline-flex items-center gap-1 border border-emerald-500/40 bg-emerald-500/10 px-1.5 py-0.5 font-mono text-[10px] text-emerald-600 dark:text-emerald-400">
              <ShieldCheck className="h-3 w-3" />
              SERVING
            </span>
          ) : available && running ? (
            <span className="border border-border bg-background px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
              READY
            </span>
          ) : available ? (
            <span className="border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 font-mono text-[10px] text-amber-600 dark:text-amber-400">
              {status?.backend_state || 'STOPPED'}
            </span>
          ) : (
            <span className="border border-border bg-background px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
              NOT INSTALLED
            </span>
          )}
        </div>

        <div className="flex items-center gap-2">
          {available && running && !serveActive && (
            <label className="flex items-center gap-1 text-[11px] text-muted-foreground">
              <span>Port</span>
              <input
                type="number"
                min={1}
                max={65535}
                aria-label="Tailscale Serve HTTPS port"
                value={portInput}
                onChange={(e) => setPortInput(e.target.value)}
                disabled={toggling}
                className="h-7 w-16 border border-border bg-background px-1.5 font-mono text-[11px] text-foreground focus:border-primary focus:outline-none"
              />
            </label>
          )}
          <button
            type="button"
            role="switch"
            aria-checked={serveActive}
            aria-label={
              serveActive ? 'Disable Tailscale Serve' : 'Enable Tailscale Serve'
            }
            disabled={!canToggle}
            onClick={() => void handleToggle(!serveActive)}
            className={cn(
              'inline-flex h-7 items-center gap-1.5 border px-2.5 text-[11px] font-medium transition-colors disabled:opacity-50 disabled:cursor-not-allowed',
              serveActive
                ? 'border-destructive/40 bg-destructive/10 text-destructive hover:bg-destructive/15'
                : 'border-primary bg-primary text-primary-foreground hover:bg-primary/90',
            )}
          >
            {toggling && <Loader2 className="h-3 w-3 animate-spin" />}
            <span>{serveActive ? 'Stop Serve' : 'Enable Serve'}</span>
          </button>
        </div>
      </div>

      {!available && !loading && (
        <p className="text-[11px] text-muted-foreground">
          Install and connect Tailscale on this host to expose the control plane
          over private tailnet HTTPS without opening LAN ports.
        </p>
      )}

      {available && !running && !loading && (
        <p className="text-[11px] text-muted-foreground">
          Tailscale is installed but not running (state:{' '}
          <code className="font-mono text-foreground">
            {status?.backend_state || 'unknown'}
          </code>
          ). Run <code className="font-mono text-foreground">tailscale up</code>{' '}
          on this host first.
        </p>
      )}

      {securityBlocked && (
        <div
          className="flex items-start gap-2 border border-destructive/40 bg-destructive/10 p-2 text-[11px] text-destructive"
          role="alert"
        >
          <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
          <span>{status?.security_block_reason}</span>
        </div>
      )}

      {status?.serve_conflict && !serveActive && (
        <div
          className="flex flex-wrap items-center justify-between gap-2 border border-amber-500/40 bg-amber-500/10 p-2 text-[11px] text-amber-700 dark:text-amber-400"
          role="alert"
        >
          <div className="flex items-start gap-1.5 min-w-0">
            <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>{status.serve_conflict}</span>
          </div>
          {canToggle && (
            <button
              type="button"
              onClick={() => {
                setPortInput('8443');
                void handleToggle(true, 8443);
              }}
              className="border border-amber-500/50 bg-background px-2 py-0.5 font-mono text-[10.5px] text-foreground hover:border-primary"
            >
              Use port 8443
            </button>
          )}
        </div>
      )}

      {available && running && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 font-mono text-[11px] text-muted-foreground">
          {status?.dns_name && (
            <span>
              Domain:{' '}
              <span className="text-foreground">{status.dns_name}</span>
            </span>
          )}
          {status?.tailscale_ip && (
            <span>
              IP: <span className="text-foreground">{status.tailscale_ip}</span>
            </span>
          )}
          {serveActive && status?.serve_url && (
            <span>
              URL:{' '}
              <span className="text-emerald-600 dark:text-emerald-400">
                {status.serve_url}
              </span>
            </span>
          )}
        </div>
      )}

      {onSelectURL && available && running && (
        <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
          <span className="text-[10.5px] text-muted-foreground">
            Pick Tailscale address:
          </span>
          {serveActive && status?.serve_url && (
            <button
              type="button"
              onClick={() => onSelectURL(status.serve_url!)}
              className={cn(
                'border px-2 py-0.5 font-mono text-[10.5px] transition-colors',
                normalizedSelected === normalizedServeURL
                  ? 'border-primary bg-primary/10 text-foreground font-medium'
                  : 'border-border bg-background text-muted-foreground hover:text-foreground',
              )}
            >
              {status.serve_url} (Serve HTTPS)
            </button>
          )}
          {tsDomainDirectURL && (
            <button
              type="button"
              onClick={() => onSelectURL(tsDomainDirectURL)}
              className={cn(
                'border px-2 py-0.5 font-mono text-[10.5px] transition-colors',
                normalizedSelected === tsDomainDirectURL
                  ? 'border-primary bg-primary/10 text-foreground font-medium'
                  : 'border-border bg-background text-muted-foreground hover:text-foreground',
              )}
            >
              {tsDomainDirectURL} (Domain)
            </button>
          )}
          {tsIPURL && (
            <button
              type="button"
              onClick={() => onSelectURL(tsIPURL)}
              title={
                loopbackOnly
                  ? 'Direct Tailscale IP requires computed to listen on a non-loopback address (or enable Tailscale Serve above)'
                  : 'Use direct Tailscale IP'
              }
              className={cn(
                'border px-2 py-0.5 font-mono text-[10.5px] transition-colors',
                normalizedSelected === tsIPURL
                  ? 'border-primary bg-primary/10 text-foreground font-medium'
                  : 'border-border bg-background text-muted-foreground hover:text-foreground',
              )}
            >
              {tsIPURL} (Tailscale IP)
            </button>
          )}
        </div>
      )}
    </div>
  );
}
