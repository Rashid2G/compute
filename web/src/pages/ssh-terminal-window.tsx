import { useEffect, useRef, useState } from 'react';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import '@xterm/xterm/css/xterm.css';

import { SSHTerminal } from '@/components/ssh-terminal';
import { api } from '@/lib/api';
import type { VM } from '@/lib/types';

interface SSHTerminalWindowProps {
  vmId: string;
  vms?: VM[];
  theme?: 'dark' | 'light';
  onToggleTheme?: () => void;
}

function parseHashParams(): { user: 'compute' | 'root'; mode: 'ssh' | 'console' } {
  const hash = window.location.hash || '';
  const queryIdx = hash.indexOf('?');
  if (queryIdx < 0) return { user: 'compute', mode: 'ssh' };
  const params = new URLSearchParams(hash.slice(queryIdx + 1));
  return {
    user: params.get('user') === 'root' ? 'root' : 'compute',
    mode: params.get('mode') === 'console' ? 'console' : 'ssh',
  };
}

function RawConsoleTerminal({ vmId }: { vmId: string }) {
  const containerRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!containerRef.current) return;

    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: 'block',
      fontSize: 13,
      fontFamily:
        'JetBrains Mono, Geist Mono, ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
      lineHeight: 1.25,
      scrollback: 5000,
      theme: {
        background: '#0a0a0a',
        foreground: '#f4f4f5',
        cursor: '#38bdf8',
        cursorAccent: '#0a0a0a',
        selectionBackground: 'rgba(56, 189, 248, 0.35)',
        black: '#18181b',
        red: '#ef4444',
        green: '#22c55e',
        yellow: '#eab308',
        blue: '#3b82f6',
        magenta: '#a855f7',
        cyan: '#06b6d4',
        white: '#f4f4f5',
        brightBlack: '#71717a',
        brightRed: '#f87171',
        brightGreen: '#4ade80',
        brightYellow: '#fde047',
        brightBlue: '#60a5fa',
        brightMagenta: '#c084fc',
        brightCyan: '#22d3ee',
        brightWhite: '#ffffff',
      },
    });

    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.open(containerRef.current);

    try {
      fitAddon.fit();
    } catch {
      // container might not be measured yet
    }
    term.focus();

    const wsUrl = api.consoleWSURL(vmId);
    const ws = new WebSocket(wsUrl);
    ws.binaryType = 'arraybuffer';

    ws.onopen = () => {
      try {
        fitAddon.fit();
        ws.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }));
      } catch {
        // ignore
      }
      term.focus();
    };

    ws.onmessage = (event) => {
      if (typeof event.data === 'string') {
        term.write(event.data);
      } else if (event.data instanceof ArrayBuffer) {
        term.write(new Uint8Array(event.data));
      }
    };

    const dataListener = term.onData((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(data);
      }
    });

    const binaryListener = term.onBinary((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(data);
      }
    });

    const resizeObserver = new ResizeObserver(() => {
      try {
        fitAddon.fit();
        if (ws.readyState === WebSocket.OPEN) {
          ws.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }));
        }
      } catch {
        // ignore
      }
    });
    resizeObserver.observe(containerRef.current);

    return () => {
      resizeObserver.disconnect();
      dataListener.dispose();
      binaryListener.dispose();
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
      term.dispose();
    };
  }, [vmId]);

  return (
    <div
      ref={containerRef}
      className="h-full w-full overflow-hidden p-2 text-left"
    />
  );
}

export function SSHTerminalWindow({ vmId }: SSHTerminalWindowProps) {
  const [{ user: guestUser, mode }, setParams] = useState(parseHashParams);

  useEffect(() => {
    const syncParams = () => setParams(parseHashParams());
    window.addEventListener('hashchange', syncParams);
    return () => window.removeEventListener('hashchange', syncParams);
  }, []);

  return (
    <div
      data-testid="raw-terminal-window"
      className="h-screen w-screen overflow-hidden bg-[#0a0a0a]"
    >
      {mode === 'console' ? (
        <RawConsoleTerminal vmId={vmId} />
      ) : (
        <SSHTerminal
          vmId={vmId}
          user={guestUser}
          raw
          autoFocus
          className="h-full w-full"
        />
      )}
    </div>
  );
}
