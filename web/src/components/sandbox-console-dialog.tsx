import { useCallback, useEffect, useRef, useState } from 'react';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import '@xterm/xterm/css/xterm.css';
import { Loader2, RotateCcw, Terminal as TerminalIcon, Trash2, Wifi, WifiOff } from 'lucide-react';

import { Button } from '@/components/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import { openConsoleWebSocket } from '@/lib/api';
import type { ConsoleResizeMessage, Sandbox } from '@/lib/types';
import { RuntimeBadge, StatusBadge } from '@/components/status-badge';

type ConnState = 'connecting' | 'connected' | 'disconnected' | 'error';

export function SandboxConsoleDialog({
  sandbox,
  open,
  onOpenChange,
}: {
  sandbox: Sandbox | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const [containerEl, setContainerEl] = useState<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const [connState, setConnState] = useState<ConnState>('connecting');
  const [connectSeq, setConnectSeq] = useState(0);

  const sendResize = useCallback((rows: number, cols: number) => {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    if (rows <= 0 || cols <= 0) return;
    const msg: ConsoleResizeMessage = { rows, cols };
    ws.send(JSON.stringify(msg));
  }, []);

  const handleReconnect = useCallback(() => {
    if (wsRef.current) {
      try {
        wsRef.current.close();
      } catch {
        // ignore
      }
      wsRef.current = null;
    }
    termRef.current?.reset();
    setConnState('connecting');
    setConnectSeq((c) => c + 1);
  }, []);

  const handleClear = useCallback(() => {
    termRef.current?.clear();
  }, []);

  useEffect(() => {
    if (!open || !sandbox || !containerEl) return;

    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: 'block',
      fontSize: 13,
      fontFamily:
        'JetBrains Mono, Geist Mono, ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
      lineHeight: 1.25,
      scrollback: 5000,
      theme: {
        background: '#0a0a0b',
        foreground: '#f4f4f5',
        cursor: '#e4e4e7',
        selectionBackground: 'rgba(113, 113, 122, 0.35)',
      },
    });
    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.open(containerEl);
    fitAddon.fit();
    term.focus();

    termRef.current = term;
    fitRef.current = fitAddon;

    setConnState('connecting');
    const ws = openConsoleWebSocket(sandbox.id, {
      rows: term.rows,
      cols: term.cols,
    });
    ws.binaryType = 'arraybuffer';
    wsRef.current = ws;

    const encoder = new TextEncoder();

    ws.onopen = () => {
      setConnState('connected');
      fitAddon.fit();
      sendResize(term.rows, term.cols);
    };

    ws.onmessage = (event) => {
      if (event.data instanceof ArrayBuffer) {
        term.write(new Uint8Array(event.data));
      } else if (typeof event.data === 'string') {
        term.write(event.data);
      }
    };

    ws.onerror = () => {
      setConnState('error');
    };

    ws.onclose = () => {
      setConnState((prev) => (prev === 'error' ? 'error' : 'disconnected'));
    };

    const dataDisposable = term.onData((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(encoder.encode(data));
      }
    });

    const resizeDisposable = term.onResize(({ rows, cols }) => {
      sendResize(rows, cols);
    });

    const observer = new ResizeObserver(() => {
      try {
        fitAddon.fit();
        sendResize(term.rows, term.cols);
      } catch {
        // ignore layout errors during dialog close
      }
    });
    observer.observe(containerEl);

    return () => {
      observer.disconnect();
      dataDisposable.dispose();
      resizeDisposable.dispose();
      ws.onopen = null;
      ws.onmessage = null;
      ws.onerror = null;
      ws.onclose = null;
      try {
        ws.close();
      } catch {
        // ignore
      }
      wsRef.current = null;
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
    };
  }, [open, sandbox?.id, containerEl, connectSeq, sendResize]);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-5xl h-[80vh] flex flex-col p-0 gap-0 overflow-hidden">
        <DialogHeader className="px-4 py-3 border-b border-border flex-row items-center justify-between space-y-0">
          <div className="flex items-center gap-3 min-w-0">
            <TerminalIcon className="h-4 w-4 text-muted-foreground shrink-0" />
            <div className="min-w-0">
              <DialogTitle className="text-sm font-medium flex items-center gap-2">
                <span className="truncate">{sandbox?.name || sandbox?.id}</span>
                {sandbox && <RuntimeBadge runtime={sandbox.spec.runtime} />}
                {sandbox && <StatusBadge status={sandbox.status.phase} />}
              </DialogTitle>
              <DialogDescription className="text-xs font-mono truncate">
                {sandbox?.binding?.node_id
                  ? `node: ${sandbox.binding.node_id}`
                  : 'unbound'}
                {sandbox?.status.endpoints?.overlay_ip
                  ? ` · ip: ${sandbox.status.endpoints.overlay_ip}`
                  : ''}
              </DialogDescription>
            </div>
          </div>

          <div className="flex items-center gap-2 pr-6">
            <span className="flex items-center gap-1.5 text-[11px] font-mono text-muted-foreground">
              {connState === 'connecting' && (
                <>
                  <Loader2 className="h-3 w-3 animate-spin" />
                  connecting
                </>
              )}
              {connState === 'connected' && (
                <>
                  <Wifi className="h-3 w-3 text-emerald-500" />
                  connected
                </>
              )}
              {connState === 'disconnected' && (
                <>
                  <WifiOff className="h-3 w-3 text-muted-foreground" />
                  disconnected
                </>
              )}
              {connState === 'error' && (
                <>
                  <WifiOff className="h-3 w-3 text-destructive" />
                  error
                </>
              )}
            </span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 px-2 text-xs"
              onClick={handleClear}
              aria-label="Clear terminal"
            >
              <Trash2 className="h-3 w-3" />
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 px-2 text-xs"
              onClick={handleReconnect}
              aria-label="Reconnect console"
            >
              <RotateCcw className="h-3 w-3 mr-1" />
              Reconnect
            </Button>
          </div>
        </DialogHeader>

        <div className="flex-1 bg-[#0a0a0b] p-2 overflow-hidden">
          <div ref={setContainerEl} className="h-full w-full" />
        </div>
      </DialogContent>
    </Dialog>
  );
}
