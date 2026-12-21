import { useEffect, useRef, useState } from 'react';
import { FitAddon } from '@xterm/addon-fit';
import { Terminal as XTerm } from '@xterm/xterm';
import '@xterm/xterm/css/xterm.css';
import { Loader2, RefreshCw, Terminal, Trash2, Wifi, WifiOff, X } from 'lucide-react';

import { api } from '@/lib/api';
import type { WorkerNodeRecord } from '@/lib/types';
import { cn } from '@/lib/utils';

interface WorkerShellModalProps {
  node: WorkerNodeRecord;
  onClose: () => void;
}

export function WorkerShellModal({ node, onClose }: WorkerShellModalProps) {
  const [status, setStatus] = useState<'connecting' | 'connected' | 'closed' | 'error'>('connecting');
  const [statusMessage, setStatusMessage] = useState<string>('Opening host PTY session…');
  const [sessionEpoch, setSessionEpoch] = useState(0);

  const containerRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<XTerm | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);

  useEffect(() => {
    const container = containerRef.current;
    if (!container) return;

    setStatus('connecting');
    setStatusMessage('Opening host PTY session…');

    const term = new XTerm({
      cursorBlink: true,
      cursorStyle: 'block',
      fontSize: 13,
      fontFamily:
        'JetBrains Mono, Geist Mono, ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
      lineHeight: 1.25,
      scrollback: 5000,
      theme: {
        background: '#0b0e14',
        foreground: '#e6edf3',
        cursor: '#e6edf3',
        selectionBackground: 'rgba(99, 102, 241, 0.35)',
      },
    });
    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.open(container);
    try {
      fitAddon.fit();
    } catch {
      // ignore initial fit if hidden
    }
    term.focus();
    termRef.current = term;
    fitRef.current = fitAddon;

    const initialCols = Math.max(40, term.cols || 100);
    const initialRows = Math.max(12, term.rows || 30);
    const url = api.workerShellWSURL(node.id, initialCols, initialRows);
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    wsRef.current = ws;

    const encoder = new TextEncoder();
    const decoder = new TextDecoder();

    const sendResize = (cols: number, rows: number) => {
      if (ws.readyState !== WebSocket.OPEN) return;
      if (cols > 0 && rows > 0) {
        ws.send(JSON.stringify({ type: 'resize', cols, rows }));
      }
    };

    ws.onopen = () => {
      setStatus('connected');
      setStatusMessage(`Connected to ${node.name} (${node.id})`);
      try {
        fitAddon.fit();
        sendResize(term.cols, term.rows);
      } catch {
        // ignore
      }
      term.focus();
    };

    ws.onmessage = (event) => {
      if (event.data instanceof ArrayBuffer) {
        term.write(new Uint8Array(event.data));
      } else if (typeof event.data === 'string') {
        term.write(decoder.decode(encoder.encode(event.data)));
      }
    };

    ws.onerror = () => {
      setStatus('error');
      setStatusMessage('WebSocket connection error');
      term.writeln('\r\n\x1b[31m[host shell connection error]\x1b[0m');
    };

    ws.onclose = (ev) => {
      setStatus((cur) => (cur === 'error' ? 'error' : 'closed'));
      const msg = ev.reason ? `Session closed: ${ev.reason}` : 'Session closed';
      setStatusMessage(msg);
      term.writeln(`\r\n\x1b[90m[${msg}]\x1b[0m`);
    };

    const dataDisposable = term.onData((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(encoder.encode(data));
      }
    });

    const resizeDisposable = term.onResize(({ cols, rows }) => {
      sendResize(cols, rows);
    });

    const ro = new ResizeObserver(() => {
      try {
        fitAddon.fit();
      } catch {
        // ignore
      }
    });
    ro.observe(container);

    return () => {
      ro.disconnect();
      dataDisposable.dispose();
      resizeDisposable.dispose();
      wsRef.current = null;
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
    };
  }, [node.id, node.name, sessionEpoch]);

  function sendRaw(text: string) {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(new TextEncoder().encode(text));
    termRef.current?.focus();
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
      role="dialog"
      aria-modal="true"
      aria-label={`Host Shell — ${node.name}`}
    >
      <div className="flex h-[78vh] w-full max-w-5xl flex-col border border-border bg-card shadow-lg">
        <div className="flex items-center justify-between border-b border-border px-4 py-3">
          <div className="flex items-center gap-2.5">
            <Terminal className="h-4 w-4 text-primary" />
            <div>
              <div className="flex items-center gap-2">
                <h3 className="text-[13px] font-semibold text-foreground">
                  Host Shell — {node.name}
                </h3>
                <span
                  className={cn(
                    'inline-flex items-center gap-1 border px-1.5 py-0.5 font-mono text-[10px] uppercase',
                    status === 'connected' &&
                      'border-emerald-500/40 bg-emerald-500/10 text-emerald-400',
                    status === 'connecting' &&
                      'border-primary/40 bg-primary/10 text-primary',
                    (status === 'closed' || status === 'error') &&
                      'border-destructive/40 bg-destructive/10 text-destructive',
                  )}
                >
                  {status === 'connecting' ? (
                    <Loader2 className="h-2.5 w-2.5 animate-spin" />
                  ) : status === 'connected' ? (
                    <Wifi className="h-2.5 w-2.5" />
                  ) : (
                    <WifiOff className="h-2.5 w-2.5" />
                  )}
                  <span>{status}</span>
                </span>
              </div>
              <p className="font-mono text-[11px] text-muted-foreground">
                {statusMessage}
              </p>
            </div>
          </div>
          <div className="flex items-center gap-1.5">
            <button
              type="button"
              onClick={() => sendRaw('\x03')}
              disabled={status !== 'connected'}
              title="Send Ctrl+C"
              className="border border-border bg-background px-2 py-1 font-mono text-[11px] text-muted-foreground hover:text-foreground disabled:opacity-40"
            >
              Ctrl+C
            </button>
            <button
              type="button"
              onClick={() => {
                termRef.current?.clear();
                termRef.current?.focus();
              }}
              title="Clear terminal buffer"
              className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-muted-foreground hover:text-foreground"
            >
              <Trash2 className="h-3 w-3" />
              <span>Clear</span>
            </button>
            <button
              type="button"
              onClick={() => setSessionEpoch((n) => n + 1)}
              title="Reconnect Shell"
              className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-muted-foreground hover:text-foreground"
            >
              <RefreshCw className="h-3 w-3" />
              <span>Reconnect</span>
            </button>
            <button
              type="button"
              onClick={onClose}
              aria-label="Close host shell"
              className="border border-border bg-background p-1 text-muted-foreground hover:text-foreground"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>

        <div
          ref={containerRef}
          onClick={() => termRef.current?.focus()}
          className="flex-1 overflow-hidden bg-[#0b0e14] p-2"
        />
      </div>
    </div>
  );
}
