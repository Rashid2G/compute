import {
  AlertTriangle,
  Check,
  Info,
  Loader2,
  XCircle,
} from 'lucide-react';
import { Toaster as Sonner, toast, type ToasterProps } from 'sonner';

const ERROR_TOAST_DURATION_MS = 8000;
const WARNING_TOAST_DURATION_MS = 6000;
const PATCH_GUARD = Symbol.for('compute.sonner.defaults-installed');

function extractText(value: unknown): string {
  if (typeof value === 'string') return value.trim();
  if (typeof value === 'number') return String(value);
  return '';
}

async function copyErrorText(text: string): Promise<boolean> {
  if (!text) return false;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
    const textarea = document.createElement('textarea');
    textarea.value = text;
    textarea.style.position = 'fixed';
    textarea.style.opacity = '0';
    document.body.appendChild(textarea);
    textarea.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}

function installToastDefaults(): void {
  const target = toast as unknown as Record<symbol, boolean>;
  if (target[PATCH_GUARD]) return;
  target[PATCH_GUARD] = true;

  const baseError = toast.error.bind(toast);
  const baseWarning = toast.warning.bind(toast);

  toast.error = (message, data) => {
    const titleText = extractText(message);
    const descriptionText = extractText(data?.description);
    const copyPayload = [titleText, descriptionText].filter(Boolean).join('\n');

    const nextData = {
      duration: ERROR_TOAST_DURATION_MS,
      ...data,
    };

    if (!nextData.action && copyPayload) {
      nextData.action = {
        label: 'Copy',
        onClick: (event) => {
          event.preventDefault();
          void copyErrorText(copyPayload).then((ok) => {
            if (ok) {
              toast.success('Error copied', { duration: 1500 });
            }
          });
        },
      };
    }

    return baseError(message, nextData);
  };

  toast.warning = (message, data) => {
    return baseWarning(message, {
      duration: WARNING_TOAST_DURATION_MS,
      ...data,
    });
  };
}

installToastDefaults();

export function Toaster({ theme = 'light', ...props }: ToasterProps) {
  return (
    <Sonner
      theme={theme}
      position="top-center"
      offset={12}
      mobileOffset={10}
      gap={6}
      visibleToasts={2}
      expand={false}
      closeButton
      duration={3000}
      className="compute-toaster"
      icons={{
        success: <Check className="h-3.5 w-3.5 text-[var(--success)]" />,
        info: <Info className="h-3.5 w-3.5 text-[var(--info)]" />,
        warning: <AlertTriangle className="h-3.5 w-3.5 text-[var(--warning)]" />,
        error: <XCircle className="h-3.5 w-3.5 text-[var(--destructive)]" />,
        loading: <Loader2 className="h-3.5 w-3.5 animate-spin text-muted-foreground" />,
      }}
      toastOptions={{
        unstyled: true,
        classNames: {
          toast: 'compute-toast',
          title: 'compute-toast-title',
          description: 'compute-toast-description',
          icon: 'compute-toast-icon',
          closeButton: 'compute-toast-close',
          actionButton: 'compute-toast-action',
          cancelButton: 'compute-toast-cancel',
        },
      }}
      {...props}
    />
  );
}
