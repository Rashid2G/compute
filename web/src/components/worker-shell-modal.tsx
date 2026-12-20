import { useEffect, useRef, useState } from 'react';
import { Loader2, RefreshCw, Terminal, X } from 'lucide-react';

import { api } from '@/lib/api';
import type { WorkerNodeRecord } from '@/lib/types';

interface WorkerShellModalProps {
  node: WorkerNodeRecord;
  onClose: () => void;
}

export function WorkerShellModal({ node, onClose }: WorkerShellModalProps) {
  const [status, setStatus] = useState<'connecting' | 'connected' | 'closed' | 'error'>('connecting');
  const [statusMessage, setStatusMessage] = useState<string>('Opening host PTY session…');
  const [output, setOutput] = useState<string>('');
  const [commandInput, setCommandInput] = useState<string>('');
  const [sessionEpoch, setSessionEpoch] = useState(0);

  const wsRef = useRef<WebSocket | null>(null);
  const outputRef = useRef<HTMLPreElement | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    setStatus('connecting');
    setStatusMessage('Opening host PTY session…');
    const url = api.workerShellWSURL(node.id, 100, 30);
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    wsRef.current = ws;

    const decoder = new TextDecoder();

    ws.onopen = () => {
      setStatus('connected');
      setStatusMessage(`Connected to ${node.name} (${node.id})`);
      inputRef.current?.focus();
    };

    ws.onmessage = (event) => {
      let chunk = '';
      if (event.data instanceof ArrayBuffer) {
        chunk = decoder.decode(new Uint8Array(event.data), { stream: true });
      } else if (typeof event.data === 'string') {
        chunk = event.data;
      }
      if (chunk) {
        setOutput((prev) => {
          const next = prev + chunk;
          return next.length > 64000 ? next.slice(next.length - 64000) : next;
        });
      }
    };

    ws.onerror = () => {
      setStatus('error');
      setStatusMessage('WebSocket connection error');
    };

    ws.onclose = (ev) => {
      setStatus((cur) => (cur === 'error' ? 'error' : 'closed'));
      setStatusMessage(ev.reason ? `Session closed: ${ev.reason}` : 'Session closed');
    };

    return () => {
      wsRef.current = null;
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
    };
  }, [node.id, node.name, sessionEpoch]);

  useEffect(() => {
    if (outputRef.current) {
      outputRef.current.scrollTop = outputRef.current.scrollHeight;
    }
  }, [output]);

  function sendRaw(text: string) {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(new TextEncoder().encode(text));
  }

  function handleSendCommand(e: React.FormEvent) {
    e.preventDefault();
    sendRaw(commandInput + '\n');
    setCommandInput('');
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
      role="dialog"
      aria-modal="true"
      aria-label={`Host Shell — ${node.name}`}
    >
      <div className="flex h-[75vh] w-full max-w-4xl flex-col border border-border bg-card shadow-lg">
        <div className="flex items-center justify-between border-b border-border px-4 py-3">
          <div className="flex items-center gap-2">
            <Terminal className="h-4 w-4 text-primary" />
            <div>
              <h3 className="text-[13px] font-semibold text-foreground">
                Host Shell — {node.name}
              </h3>
              <p className="font-mono text-[11px] text-muted-foreground">
                {statusMessage}
              </p>
            </div>
          </div>
          <div className="flex items-center gap-2">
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
                setOutput('');
                setSessionEpoch((n) => n + 1);
              }}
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

        <pre
          ref={outputRef}
          className="flex-1 overflow-auto bg-[#0b0e14] p-3 font-mono text-[12px] leading-relaxed text-[#e6edf3] whitespace-pre-wrap break-words"
        >
          {output || (status === 'connecting' ? 'Connecting to worker host PTY…\n' : '')}
        </pre>

        <form
          onSubmit={handleSendCommand}
          className="flex items-center gap-2 border-t border-border bg-background px-3 py-2"
        >
          <span className="font-mono text-[12px] text-muted-foreground">$</span>
          <input
            ref={inputRef}
            type="text"
            value={commandInput}
            onChange={(e) => setCommandInput(e.target.value)}
            disabled={status !== 'connected'}
            placeholder={
              status === 'connected'
                ? 'Type command and press Enter…'
                : 'Shell disconnected'
            }
            className="h-8 flex-1 bg-transparent font-mono text-[12px] text-foreground placeholder:text-muted-foreground focus:outline-none disabled:opacity-50"
          />
          <button
            type="submit"
            disabled={status !== 'connected'}
            className="inline-flex h-8 items-center gap-1.5 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover disabled:opacity-50"
          >
            {status === 'connecting' && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            <span>Send</span>
          </button>
        </form>
      </div>
    </div>
  );
}
