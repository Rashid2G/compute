import { useEffect, useMemo, useState } from 'react';
import {
  AlertCircle,
  ChevronDown,
  ChevronUp,
  Cpu,
  HardDrive,
  Layers,
  Loader2,
  Package,
  Plus,
  RotateCw,
  Terminal,
  X,
} from 'lucide-react';
import { toast } from 'sonner';

import { api, errorMessage } from '@/lib/api';
import type { ImageListItem, JobRecord, Template } from '@/lib/types';

export interface ImageBuilderInitialValues {
  name?: string;
  description?: string;
  base_image?: string;
  packages?: string[];
  script?: string;
  vcpus?: number;
  memory_mb?: number;
  disk_mb?: number;
}

interface ImageBuilderProps {
  images: ImageListItem[];
  templates: Template[];
  initialValues?: ImageBuilderInitialValues | null;
  onClearInitialValues?: () => void;
  onBuildStarted: (job: JobRecord) => void;
}

const IMAGE_NAME_RE = /^[a-z0-9][a-z0-9_.-]*$/;

const PRESETS: { id: string; label: string; description: string; packages: string[] }[] = [
  {
    id: 'minimal',
    label: 'Minimal',
    description: 'curl & git',
    packages: ['curl', 'git'],
  },
  {
    id: 'python',
    label: 'Python',
    description: 'pip & venv',
    packages: ['curl', 'git', 'python3-pip', 'python3-venv'],
  },
  {
    id: 'node',
    label: 'Node.js',
    description: 'node & npm',
    packages: ['curl', 'git', 'nodejs', 'npm'],
  },
  {
    id: 'go',
    label: 'Go',
    description: 'golang & build tools',
    packages: ['curl', 'git', 'build-essential', 'golang'],
  },
  {
    id: 'docker',
    label: 'Docker',
    description: 'docker.io & tools',
    packages: ['curl', 'git', 'docker.io', 'jq'],
  },
];

const QUICK_PACKAGES = [
  'curl',
  'git',
  'build-essential',
  'jq',
  'python3-pip',
  'python3-venv',
  'nodejs',
  'npm',
  'golang',
  'rustc',
  'docker.io',
  'sqlite3',
  'postgresql-client',
  'tmux',
  'htop',
  'zsh',
];

export function ImageBuilder({
  images,
  templates,
  initialValues,
  onClearInitialValues,
  onBuildStarted,
}: ImageBuilderProps) {
  const baseImageOptions = useMemo(() => {
    const seen = new Set<string>();
    const options: { value: string; label: string }[] = [];
    for (const img of images) {
      const id = img.name || img.id;
      if (!id || seen.has(id)) continue;
      seen.add(id);
      options.push({
        value: id,
        label: img.kind === 'base' ? `${id} (base)` : id,
      });
    }
    if (!seen.has('ubuntu-24')) {
      options.unshift({ value: 'ubuntu-24', label: 'ubuntu-24 (default)' });
    }
    return options;
  }, [images]);

  const [name, setName] = useState(initialValues?.name || '');
  const [description, setDescription] = useState(initialValues?.description || '');
  const [baseImage, setBaseImage] = useState(initialValues?.base_image || 'ubuntu-24');
  const [packages, setPackages] = useState<string[]>(initialValues?.packages || ['curl', 'git']);
  const [packageInput, setPackageInput] = useState('');
  const [script, setScript] = useState(initialValues?.script || '');
  const [vcpus, setVcpus] = useState(initialValues?.vcpus || 2);
  const [memoryMB, setMemoryMB] = useState(initialValues?.memory_mb || 2048);
  const [diskMB, setDiskMB] = useState(initialValues?.disk_mb || 10240);
  const [showScript, setShowScript] = useState(Boolean(initialValues?.script?.trim()));
  const [showResources, setShowResources] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  useEffect(() => {
    if (!initialValues) return;
    setName(initialValues.name || '');
    setDescription(initialValues.description || '');
    setBaseImage(initialValues.base_image || 'ubuntu-24');
    setPackages(initialValues.packages ? [...initialValues.packages] : ['curl', 'git']);
    setScript(initialValues.script || '');
    setVcpus(initialValues.vcpus || 2);
    setMemoryMB(initialValues.memory_mb || 2048);
    setDiskMB(initialValues.disk_mb || 10240);
    setShowScript(Boolean(initialValues.script?.trim()));
    setShowResources(
      Boolean(
        (initialValues.vcpus && initialValues.vcpus !== 2) ||
          (initialValues.memory_mb && initialValues.memory_mb !== 2048) ||
          (initialValues.disk_mb && initialValues.disk_mb !== 10240),
      ),
    );
    setFormError(null);
  }, [initialValues]);

  const cleanName = name.trim().toLowerCase();
  const nameInvalid = cleanName.length > 0 && !IMAGE_NAME_RE.test(cleanName);
  const overwritesTemplate = templates.some((t) => t.name === cleanName);

  function togglePackage(pkg: string) {
    setPackages((prev) => (prev.includes(pkg) ? prev.filter((p) => p !== pkg) : [...prev, pkg]));
  }

  function addPackagesFromInput() {
    const parts = packageInput
      .split(/[\s,]+/)
      .map((p) => p.trim())
      .filter(Boolean);
    if (parts.length === 0) return;
    setPackages((prev) => {
      const next = [...prev];
      for (const p of parts) {
        if (!next.includes(p)) next.push(p);
      }
      return next;
    });
    setPackageInput('');
  }

  function applyPreset(presetId: string) {
    const preset = PRESETS.find((p) => p.id === presetId);
    if (!preset) return;
    setPackages([...preset.packages]);
    if (!cleanName) {
      setName(`${preset.id}-dev`);
    }
    setFormError(null);
  }

  function resetForm() {
    setName('');
    setDescription('');
    setBaseImage('ubuntu-24');
    setPackages(['curl', 'git']);
    setPackageInput('');
    setScript('');
    setVcpus(2);
    setMemoryMB(2048);
    setDiskMB(10240);
    setShowScript(false);
    setShowResources(false);
    setFormError(null);
    onClearInitialValues?.();
  }

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    setFormError(null);

    if (!cleanName) {
      setFormError('Image name is required.');
      return;
    }
    if (!IMAGE_NAME_RE.test(cleanName)) {
      setFormError(
        'Image name must start with a letter or number and contain only lowercase letters, numbers, dashes, underscores, and dots.',
      );
      return;
    }

    // Include any pending package text the user typed without pressing Add
    const pendingParts = packageInput
      .split(/[\s,]+/)
      .map((p) => p.trim())
      .filter(Boolean);
    const finalPackages = [...packages];
    for (const p of pendingParts) {
      if (!finalPackages.includes(p)) finalPackages.push(p);
    }
    if (pendingParts.length > 0) {
      setPackages(finalPackages);
      setPackageInput('');
    }

    setSubmitting(true);
    try {
      const job = await api.prepareImage({
        name: cleanName,
        description: description.trim() || undefined,
        base_image: baseImage,
        packages: finalPackages,
        script: script.trim() || undefined,
        vcpus,
        memory_mb: memoryMB,
        disk_mb: diskMB,
      });
      toast.success(`Build started for "${cleanName}"`);
      onClearInitialValues?.();
      onBuildStarted(job);
    } catch (err) {
      const msg = errorMessage(err);
      setFormError(msg);
      toast.error(`Failed to start image build: ${msg}`);
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <form
      onSubmit={handleSubmit}
      className="border border-border bg-card p-5 space-y-5"
      noValidate
    >
      <div className="flex items-start justify-between gap-4 border-b border-border pb-4">
        <div>
          <h2 className="text-base font-semibold tracking-tight text-foreground">
            Create Custom Image
          </h2>
          <p className="mt-1 text-xs text-muted-foreground">
            Launch an isolated builder VM, install packages, and save the result as a reusable
            template.
          </p>
        </div>
        {initialValues && (
          <button
            type="button"
            onClick={resetForm}
            className="inline-flex items-center gap-1.5 border border-border px-2.5 py-1 text-xs text-muted-foreground hover:bg-muted hover:text-foreground"
          >
            <RotateCw className="h-3 w-3" />
            Reset
          </button>
        )}
      </div>

      {formError && (
        <div
          role="alert"
          className="flex items-start gap-2.5 border border-destructive/40 bg-destructive/10 px-3.5 py-2.5 text-xs text-destructive"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
          <div className="space-y-0.5">
            <div className="font-medium">Could not start image build</div>
            <div>{formError}</div>
          </div>
        </div>
      )}

      {/* Name & Base Image */}
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <label htmlFor="image-name" className="block text-xs font-medium text-foreground">
            Image name <span className="text-destructive">*</span>
          </label>
          <input
            id="image-name"
            type="text"
            value={name}
            onChange={(e) => {
              setName(e.target.value);
              if (formError) setFormError(null);
            }}
            placeholder="e.g. python-ml, node-ci"
            autoComplete="off"
            className="w-full border border-input bg-background px-3 py-2 text-sm text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
          />
          {nameInvalid ? (
            <p className="text-[11px] text-destructive">
              Use lowercase letters, numbers, dashes, underscores, or dots.
            </p>
          ) : overwritesTemplate ? (
            <p className="text-[11px] text-amber-500">
              A template named &ldquo;{cleanName}&rdquo; already exists and will be updated.
            </p>
          ) : (
            <p className="text-[11px] text-muted-foreground">Saved as a launchable template.</p>
          )}
        </div>

        <div className="space-y-1.5">
          <label htmlFor="base-image" className="block text-xs font-medium text-foreground">
            Base image
          </label>
          <div className="relative">
            <Layers className="pointer-events-none absolute left-3 top-2.5 h-4 w-4 text-muted-foreground" />
            <select
              id="base-image"
              value={baseImage}
              onChange={(e) => setBaseImage(e.target.value)}
              className="w-full appearance-none border border-input bg-background py-2 pl-9 pr-3 text-sm text-foreground focus:border-primary focus:outline-none"
            >
              {baseImageOptions.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </div>
          <p className="text-[11px] text-muted-foreground">Starting OS image for the build VM.</p>
        </div>
      </div>

      {/* Quick Presets */}
      <div className="space-y-2">
        <div className="text-xs font-medium text-foreground">Quick presets</div>
        <div className="flex flex-wrap gap-2">
          {PRESETS.map((preset) => (
            <button
              key={preset.id}
              type="button"
              onClick={() => applyPreset(preset.id)}
              className="border border-border bg-background px-3 py-1.5 text-left transition-colors hover:border-primary/60 hover:bg-muted"
            >
              <div className="text-xs font-medium text-foreground">{preset.label}</div>
              <div className="text-[10px] text-muted-foreground">{preset.description}</div>
            </button>
          ))}
        </div>
      </div>

      {/* Packages */}
      <div className="space-y-2.5">
        <div className="flex items-center justify-between">
          <label htmlFor="package-input" className="inline-flex items-center gap-1.5 text-xs font-medium text-foreground">
            <Package className="h-3.5 w-3.5 text-muted-foreground" />
            Apt packages ({packages.length})
          </label>
          {packages.length > 0 && (
            <button
              type="button"
              onClick={() => setPackages([])}
              className="text-[11px] text-muted-foreground hover:text-foreground"
            >
              Clear all
            </button>
          )}
        </div>

        <div className="flex gap-2">
          <input
            id="package-input"
            type="text"
            value={packageInput}
            onChange={(e) => setPackageInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault();
                addPackagesFromInput();
              }
            }}
            placeholder="Add packages (space or comma separated, e.g. ripgrep fd-find)"
            className="flex-1 border border-input bg-background px-3 py-1.5 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
          />
          <button
            type="button"
            onClick={addPackagesFromInput}
            className="inline-flex items-center gap-1 border border-border bg-background px-3 py-1.5 text-xs font-medium text-foreground hover:bg-muted"
          >
            <Plus className="h-3.5 w-3.5" />
            Add
          </button>
        </div>

        <div className="flex flex-wrap gap-1.5">
          {QUICK_PACKAGES.map((pkg) => {
            const active = packages.includes(pkg);
            return (
              <button
                key={pkg}
                type="button"
                onClick={() => togglePackage(pkg)}
                aria-pressed={active}
                className={`border px-2 py-1 text-[11px] font-mono transition-colors ${
                  active
                    ? 'border-primary bg-primary/15 text-primary'
                    : 'border-border bg-background text-muted-foreground hover:border-foreground/30 hover:text-foreground'
                }`}
              >
                {pkg}
              </button>
            );
          })}
          {packages
            .filter((p) => !QUICK_PACKAGES.includes(p))
            .map((pkg) => (
              <button
                key={pkg}
                type="button"
                onClick={() => togglePackage(pkg)}
                className="inline-flex items-center gap-1 border border-primary bg-primary/15 px-2 py-1 text-[11px] font-mono text-primary"
              >
                {pkg}
                <X className="h-3 w-3" />
              </button>
            ))}
        </div>
      </div>

      {/* Collapsible Setup Script */}
      <div className="border border-border bg-background/60">
        <button
          type="button"
          onClick={() => setShowScript((v) => !v)}
          className="flex w-full items-center justify-between px-3.5 py-2.5 text-xs font-medium text-foreground hover:bg-muted/50"
        >
          <span className="inline-flex items-center gap-2">
            <Terminal className="h-3.5 w-3.5 text-muted-foreground" />
            Setup script (optional)
            {script.trim() && (
              <span className="border border-primary/40 bg-primary/10 px-1.5 py-0.5 text-[10px] text-primary">
                Configured
              </span>
            )}
          </span>
          {showScript ? (
            <ChevronUp className="h-3.5 w-3.5 text-muted-foreground" />
          ) : (
            <ChevronDown className="h-3.5 w-3.5 text-muted-foreground" />
          )}
        </button>
        {showScript && (
          <div className="border-t border-border p-3.5 space-y-2">
            <textarea
              id="setup-script"
              rows={5}
              value={script}
              onChange={(e) => setScript(e.target.value)}
              placeholder={'# Runs after apt packages are installed\nnpm install -g pnpm'}
              className="w-full border border-input bg-background p-2.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
            />
            <p className="text-[11px] text-muted-foreground">
              Executed as bash inside the builder VM after installing the packages above.
            </p>
          </div>
        )}
      </div>

      {/* Collapsible Builder Resources */}
      <div className="border border-border bg-background/60">
        <button
          type="button"
          onClick={() => setShowResources((v) => !v)}
          className="flex w-full items-center justify-between px-3.5 py-2.5 text-xs font-medium text-foreground hover:bg-muted/50"
        >
          <span className="inline-flex items-center gap-2">
            <Cpu className="h-3.5 w-3.5 text-muted-foreground" />
            Builder VM resources
            <span className="text-[11px] font-normal text-muted-foreground">
              {vcpus} vCPU · {memoryMB} MB RAM · {Math.round(diskMB / 1024)} GB disk
            </span>
          </span>
          {showResources ? (
            <ChevronUp className="h-3.5 w-3.5 text-muted-foreground" />
          ) : (
            <ChevronDown className="h-3.5 w-3.5 text-muted-foreground" />
          )}
        </button>
        {showResources && (
          <div className="grid grid-cols-1 gap-3 border-t border-border p-3.5 sm:grid-cols-3">
            <label className="space-y-1 text-xs">
              <span className="text-muted-foreground">vCPUs</span>
              <input
                type="number"
                min={1}
                max={16}
                value={vcpus}
                onChange={(e) => setVcpus(Math.max(1, Number(e.target.value) || 2))}
                className="w-full border border-input bg-background px-2.5 py-1.5 text-xs text-foreground focus:border-primary focus:outline-none"
              />
            </label>
            <label className="space-y-1 text-xs">
              <span className="text-muted-foreground">Memory (MB)</span>
              <input
                type="number"
                min={512}
                step={512}
                value={memoryMB}
                onChange={(e) => setMemoryMB(Math.max(512, Number(e.target.value) || 2048))}
                className="w-full border border-input bg-background px-2.5 py-1.5 text-xs text-foreground focus:border-primary focus:outline-none"
              />
            </label>
            <label className="space-y-1 text-xs">
              <span className="inline-flex items-center gap-1 text-muted-foreground">
                <HardDrive className="h-3 w-3" />
                Disk (MB)
              </span>
              <input
                type="number"
                min={2048}
                step={1024}
                value={diskMB}
                onChange={(e) => setDiskMB(Math.max(2048, Number(e.target.value) || 10240))}
                className="w-full border border-input bg-background px-2.5 py-1.5 text-xs text-foreground focus:border-primary focus:outline-none"
              />
            </label>
            <label className="space-y-1 text-xs sm:col-span-3">
              <span className="text-muted-foreground">Description (optional)</span>
              <input
                type="text"
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                placeholder="Short note about what this image includes"
                className="w-full border border-input bg-background px-2.5 py-1.5 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
              />
            </label>
          </div>
        )}
      </div>

      {/* Submit */}
      <div className="flex items-center justify-between gap-4 border-t border-border pt-4">
        <div className="text-xs text-muted-foreground">
          {packages.length > 0 ? (
            <span>
              Will install <span className="font-mono text-foreground">{packages.length}</span>{' '}
              package{packages.length === 1 ? '' : 's'}
              {script.trim() ? ' + custom script' : ''}.
            </span>
          ) : script.trim() ? (
            <span>Will run custom setup script.</span>
          ) : (
            <span>Will snapshot a clean copy of {baseImage}.</span>
          )}
        </div>
        <button
          type="submit"
          disabled={submitting || !cleanName || nameInvalid}
          className="inline-flex items-center gap-2 bg-primary px-4 py-2 text-xs font-semibold text-primary-foreground transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-50"
        >
          {submitting ? (
            <>
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
              Starting build…
            </>
          ) : (
            <>
              <Plus className="h-3.5 w-3.5" />
              Build Image
            </>
          )}
        </button>
      </div>
    </form>
  );
}
