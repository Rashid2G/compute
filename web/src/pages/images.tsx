import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  CheckCircle2,
  Clock,
  Copy,
  HardDrive,
  History as HistoryIcon,
  Layers,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  RotateCw,
  Search,
  Terminal,
  Trash2,
  X,
  Zap,
} from 'lucide-react';
import { toast } from 'sonner';

import { ImageBuilder, type ImageBuilderInitialValues } from '@/components/image-builder';
import { RunJobDialog } from '@/components/run-job-dialog';
import { api, errorMessage } from '@/lib/api';
import { formatMemory, formatRelativeTime } from '@/lib/format';
import type { PageId } from '@/lib/navigation';
import type { ImageListItem, JobLogRecord, JobRecord, Template, VM } from '@/lib/types';

interface ImagesPageProps {
  vms: VM[];
  templates?: Template[];
  images?: ImageListItem[];
  onLaunchVM?: () => void;
  onNavigate?: (page: PageId) => void;
  onRefreshCluster?: () => void;
}

type TabId = 'create' | 'templates' | 'builds';

function parseJobSpec(job: JobRecord): Record<string, any> {
  try {
    return JSON.parse(job.spec_json || '{}');
  } catch {
    return {};
  }
}

function parseJobResult(job: JobRecord): Record<string, any> {
  try {
    return JSON.parse(job.result_json || '{}');
  } catch {
    return {};
  }
}

function isImageBuildJob(job: JobRecord): boolean {
  if (job.type === 'image-build' || job.type === 'image.build' || job.source === 'image-builder') {
    return true;
  }
  const spec = parseJobSpec(job);
  return Boolean(spec.target_template);
}

function isActiveJob(job: JobRecord): boolean {
  return job.state === 'queued' || job.state === 'running' || job.state === 'assigned';
}

function jobStateBadge(state: string) {
  switch (state) {
    case 'succeeded':
    case 'completed':
      return (
        <span className="inline-flex items-center gap-1 border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 text-[11px] font-medium text-emerald-400">
          <CheckCircle2 className="h-3 w-3" />
          Succeeded
        </span>
      );
    case 'failed':
      return (
        <span className="inline-flex items-center gap-1 border border-destructive/40 bg-destructive/10 px-2 py-0.5 text-[11px] font-medium text-destructive">
          <AlertCircle className="h-3 w-3" />
          Failed
        </span>
      );
    case 'running':
    case 'assigned':
      return (
        <span className="inline-flex items-center gap-1 border border-primary/40 bg-primary/10 px-2 py-0.5 text-[11px] font-medium text-primary">
          <Loader2 className="h-3 w-3 animate-spin" />
          Building
        </span>
      );
    case 'queued':
      return (
        <span className="inline-flex items-center gap-1 border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-400">
          <Clock className="h-3 w-3" />
          Queued
        </span>
      );
    case 'cancelled':
    case 'canceled':
      return (
        <span className="inline-flex items-center gap-1 border border-border bg-muted px-2 py-0.5 text-[11px] font-medium text-muted-foreground">
          <X className="h-3 w-3" />
          Cancelled
        </span>
      );
    default:
      return (
        <span className="inline-flex items-center gap-1 border border-border bg-muted px-2 py-0.5 text-[11px] font-medium text-muted-foreground">
          {state}
        </span>
      );
  }
}

export function ImagesPage({
  vms: _vms,
  templates: propTemplates,
  images: propImages,
  onLaunchVM: _onLaunchVM,
  onNavigate,
  onRefreshCluster,
}: ImagesPageProps) {
  const [activeTab, setActiveTab] = useState<TabId>('create');
  const [templates, setTemplates] = useState<Template[]>(propTemplates || []);
  const [images, setImages] = useState<ImageListItem[]>(propImages || []);
  const [jobs, setJobs] = useState<JobRecord[]>([]);
  const [loadingJobs, setLoadingJobs] = useState(false);
  const [jobsError, setJobsError] = useState<string | null>(null);
  const [searchQuery, setSearchQuery] = useState('');

  // Pre-fill values when retrying a failed build
  const [builderInitial, setBuilderInitial] = useState<ImageBuilderInitialValues | null>(null);

  // Selected job for live log panel
  const [selectedJobId, setSelectedJobId] = useState<string | null>(null);
  const [jobLogs, setJobLogs] = useState<JobLogRecord[]>([]);
  const [loadingLogs, setLoadingLogs] = useState(false);
  const [logsError, setLogsError] = useState<string | null>(null);
  const [logFilter, setLogFilter] = useState('');
  const [autoScroll, setAutoScroll] = useState(true);
  const logContainerRef = useRef<HTMLDivElement>(null);

  // Launch VM modal from template
  const [launchTpl, setLaunchTpl] = useState<Template | null>(null);
  const [launchName, setLaunchName] = useState('');
  const [launchAutoStart, setLaunchAutoStart] = useState(true);
  const [launching, setLaunching] = useState(false);

  // Run Job dialog from template
  const [runJobTpl, setRunJobTpl] = useState<Template | null>(null);

  useEffect(() => {
    if (propTemplates) setTemplates(propTemplates);
  }, [propTemplates]);

  useEffect(() => {
    if (propImages) setImages(propImages);
  }, [propImages]);

  const loadJobs = useCallback(async () => {
    setLoadingJobs(true);
    try {
      const allJobs = await api.listJobs();
      const imageJobs = (allJobs || [])
        .filter(isImageBuildJob)
        .sort((a, b) => (b.created_at || '').localeCompare(a.created_at || ''));
      setJobs(imageJobs);
      setJobsError(null);
    } catch (err) {
      setJobsError(errorMessage(err));
    } finally {
      setLoadingJobs(false);
    }
  }, []);

  useEffect(() => {
    void loadJobs();
  }, [loadJobs]);

  const activeBuildCount = useMemo(() => jobs.filter(isActiveJob).length, [jobs]);
  const selectedJob = useMemo(
    () => jobs.find((j) => j.id === selectedJobId) || null,
    [jobs, selectedJobId],
  );
  const selectedJobIsActive = selectedJob ? isActiveJob(selectedJob) : false;

  // Poll job list while any build is active
  useEffect(() => {
    if (activeBuildCount === 0) return;
    const timer = setInterval(() => {
      void loadJobs();
    }, 2500);
    return () => clearInterval(timer);
  }, [activeBuildCount, loadJobs]);

  // Load and poll logs for selected job (keyed strictly by jobId + active flag)
  const loadLogs = useCallback(async (jobId: string) => {
    setLoadingLogs(true);
    try {
      const logs = await api.getJobLogs(jobId);
      setJobLogs(logs || []);
      setLogsError(null);
    } catch (err) {
      setLogsError(errorMessage(err));
    } finally {
      setLoadingLogs(false);
    }
  }, []);

  useEffect(() => {
    if (!selectedJobId) {
      setJobLogs([]);
      setLogsError(null);
      setLogFilter('');
      return;
    }
    void loadLogs(selectedJobId);
    if (!selectedJobIsActive) return;
    const timer = setInterval(() => {
      void loadLogs(selectedJobId);
    }, 2000);
    return () => clearInterval(timer);
  }, [selectedJobId, selectedJobIsActive, loadLogs]);

  useEffect(() => {
    if (autoScroll && logContainerRef.current) {
      logContainerRef.current.scrollTop = logContainerRef.current.scrollHeight;
    }
  }, [jobLogs, autoScroll]);

  const filteredLogs = useMemo(() => {
    const q = logFilter.trim().toLowerCase();
    if (!q) return jobLogs;
    return jobLogs.filter((l) => (l.data || '').toLowerCase().includes(q));
  }, [jobLogs, logFilter]);

  const filteredTemplates = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    if (!q) return templates;
    return templates.filter(
      (t) =>
        t.name.toLowerCase().includes(q) ||
        (t.description || '').toLowerCase().includes(q) ||
        (t.disk_path || '').toLowerCase().includes(q),
    );
  }, [templates, searchQuery]);

  const filteredJobs = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    if (!q) return jobs;
    return jobs.filter((j) => {
      const spec = parseJobSpec(j);
      const name = String(spec.target_template || j.repo_name || '').toLowerCase();
      return name.includes(q) || j.id.toLowerCase().includes(q) || j.state.toLowerCase().includes(q);
    });
  }, [jobs, searchQuery]);

  function handleBuildStarted(job: JobRecord) {
    setJobs((prev) => [job, ...prev.filter((j) => j.id !== job.id)]);
    setSelectedJobId(job.id);
    setActiveTab('builds');
    void loadJobs();
  }

  function handleRetryJob(job: JobRecord) {
    const spec = parseJobSpec(job);
    setBuilderInitial({
      name: spec.target_template || job.repo_name || '',
      description: spec.target_description || '',
      base_image: spec.image_id || 'ubuntu-24',
      packages: Array.isArray(spec.packages) ? spec.packages : ['curl', 'git'],
      script: typeof spec.script === 'string' ? spec.script : '',
      vcpus: Number(spec.vcpus) || 2,
      memory_mb: Number(spec.memory_mb) || 2048,
      disk_mb: Number(spec.disk_mb) || 10240,
    });
    setActiveTab('create');
  }

  async function handleCancelJob(jobId: string) {
    try {
      await api.cancelJob(jobId);
      toast.success('Build cancellation requested');
      void loadJobs();
    } catch (err) {
      toast.error(`Failed to cancel build: ${errorMessage(err)}`);
    }
  }

  async function handleDeleteTemplate(tpl: Template) {
    try {
      await api.deleteTemplate(tpl.id || tpl.name);
      setTemplates((prev) => prev.filter((t) => t.name !== tpl.name));
      toast.success(`Template "${tpl.name}" deleted`);
      onRefreshCluster?.();
    } catch (err) {
      toast.error(`Failed to delete template: ${errorMessage(err)}`);
    }
  }

  async function handleLaunchSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!launchTpl) return;
    setLaunching(true);
    try {
      const name = launchName.trim() || `${launchTpl.name}-${Date.now().toString(36).slice(-4)}`;
      await api.launchTemplate(launchTpl.id || launchTpl.name, {
        name,
        auto_start: launchAutoStart,
      });
      toast.success(`Sandbox "${name}" created from ${launchTpl.name}`);
      setLaunchTpl(null);
      setLaunchName('');
      onRefreshCluster?.();
      onNavigate?.('instances');
    } catch (err) {
      toast.error(`Failed to launch sandbox: ${errorMessage(err)}`);
    } finally {
      setLaunching(false);
    }
  }

  function handleCopyLogs() {
    const text = jobLogs.map((l) => l.data).join('\n');
    void navigator.clipboard.writeText(text).then(
      () => toast.success('Logs copied to clipboard'),
      () => toast.error('Could not copy logs'),
    );
  }

  return (
    <div className="mx-auto max-w-6xl space-y-6 p-6">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-4 border-b border-border pb-4">
        <div>
          <h1 className="text-xl font-semibold tracking-tight text-foreground">Images</h1>
          <p className="mt-1 text-xs text-muted-foreground">
            Build custom sandbox images and manage reusable templates.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => {
              void loadJobs();
              onRefreshCluster?.();
            }}
            className="inline-flex items-center gap-1.5 border border-border bg-background px-3 py-1.5 text-xs font-medium text-foreground hover:bg-muted"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loadingJobs ? 'animate-spin' : ''}`} />
            Refresh
          </button>
          {activeTab !== 'create' && (
            <button
              type="button"
              onClick={() => setActiveTab('create')}
              className="inline-flex items-center gap-1.5 bg-primary px-3 py-1.5 text-xs font-semibold text-primary-foreground hover:opacity-90"
            >
              <Plus className="h-3.5 w-3.5" />
              New Image
            </button>
          )}
        </div>
      </div>

      {/* Tabs */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div role="tablist" className="inline-flex border border-border bg-background">
          <button
            role="tab"
            type="button"
            aria-selected={activeTab === 'create'}
            onClick={() => setActiveTab('create')}
            className={`inline-flex items-center gap-2 px-4 py-2 text-xs font-medium transition-colors ${
              activeTab === 'create'
                ? 'bg-primary text-primary-foreground'
                : 'text-muted-foreground hover:bg-muted hover:text-foreground'
            }`}
          >
            <Plus className="h-3.5 w-3.5" />
            Create Image
          </button>
          <button
            role="tab"
            type="button"
            aria-selected={activeTab === 'templates'}
            onClick={() => setActiveTab('templates')}
            className={`inline-flex items-center gap-2 border-l border-border px-4 py-2 text-xs font-medium transition-colors ${
              activeTab === 'templates'
                ? 'bg-primary text-primary-foreground'
                : 'text-muted-foreground hover:bg-muted hover:text-foreground'
            }`}
          >
            <Layers className="h-3.5 w-3.5" />
            Templates ({templates.length})
          </button>
          <button
            role="tab"
            type="button"
            aria-selected={activeTab === 'builds'}
            onClick={() => setActiveTab('builds')}
            className={`inline-flex items-center gap-2 border-l border-border px-4 py-2 text-xs font-medium transition-colors ${
              activeTab === 'builds'
                ? 'bg-primary text-primary-foreground'
                : 'text-muted-foreground hover:bg-muted hover:text-foreground'
            }`}
          >
            <HistoryIcon className="h-3.5 w-3.5" />
            Builds ({jobs.length})
            {activeBuildCount > 0 && (
              <span className="inline-flex items-center gap-1 rounded-sm bg-emerald-500/20 px-1.5 py-0.5 text-[10px] font-semibold text-emerald-300">
                <Loader2 className="h-2.5 w-2.5 animate-spin" />
                {activeBuildCount}
              </span>
            )}
          </button>
        </div>

        {activeTab !== 'create' && (
          <div className="relative w-full sm:w-64">
            <Search className="pointer-events-none absolute left-2.5 top-2 h-3.5 w-3.5 text-muted-foreground" />
            <input
              type="search"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              placeholder={
                activeTab === 'templates' ? 'Filter templates…' : 'Filter builds by name or ID…'
              }
              className="w-full border border-input bg-background py-1.5 pl-8 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
            />
          </div>
        )}
      </div>

      {/* Create Image Tab */}
      {activeTab === 'create' && (
        <div className="grid grid-cols-1 gap-6 lg:grid-cols-3">
          <div className="lg:col-span-2">
            <ImageBuilder
              images={images}
              templates={templates}
              initialValues={builderInitial}
              onClearInitialValues={() => setBuilderInitial(null)}
              onBuildStarted={handleBuildStarted}
            />
          </div>

          <aside className="space-y-4">
            <div className="border border-border bg-card p-4 space-y-3">
              <div className="flex items-center justify-between">
                <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                  Recent Builds
                </h3>
                {jobs.length > 0 && (
                  <button
                    type="button"
                    onClick={() => setActiveTab('builds')}
                    className="text-[11px] text-primary hover:underline"
                  >
                    View all
                  </button>
                )}
              </div>

              {jobsError && (
                <div className="border border-destructive/30 bg-destructive/10 p-2 text-[11px] text-destructive">
                  {jobsError}
                </div>
              )}

              {jobs.length === 0 ? (
                <p className="text-xs text-muted-foreground">
                  No image builds yet. Start one on the left to see progress here.
                </p>
              ) : (
                <ul className="divide-y divide-border">
                  {jobs.slice(0, 5).map((job) => {
                    const spec = parseJobSpec(job);
                    const name = spec.target_template || job.repo_name || job.id;
                    return (
                      <li key={job.id} className="flex items-center justify-between gap-2 py-2.5">
                        <div className="min-w-0">
                          <div className="truncate text-xs font-medium text-foreground">{name}</div>
                          <div className="text-[10px] text-muted-foreground">
                            {job.created_at ? formatRelativeTime(job.created_at) : job.id}
                          </div>
                        </div>
                        <button
                          type="button"
                          onClick={() => {
                            setSelectedJobId(job.id);
                            setActiveTab('builds');
                          }}
                          className="shrink-0"
                        >
                          {jobStateBadge(job.state)}
                        </button>
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>

            <div className="border border-border bg-card p-4 space-y-2 text-xs text-muted-foreground">
              <div className="font-semibold text-foreground">How it works</div>
              <ol className="list-decimal space-y-1.5 pl-4">
                <li>Boots an ephemeral Firecracker builder VM from your base image.</li>
                <li>Installs selected apt packages and runs your optional script.</li>
                <li>Saves the configured disk as a reusable template.</li>
              </ol>
            </div>
          </aside>
        </div>
      )}

      {/* Templates Tab */}
      {activeTab === 'templates' && (
        <div className="space-y-6">
          {filteredTemplates.length === 0 ? (
            <div className="border border-dashed border-border bg-card p-10 text-center space-y-3">
              <Layers className="mx-auto h-8 w-8 text-muted-foreground" />
              <div className="text-sm font-medium text-foreground">
                {searchQuery ? 'No matching templates' : 'No custom templates yet'}
              </div>
              <p className="text-xs text-muted-foreground">
                {searchQuery
                  ? 'Try a different search term.'
                  : 'Create a custom image to save a reusable template.'}
              </p>
              {!searchQuery && (
                <button
                  type="button"
                  onClick={() => setActiveTab('create')}
                  className="inline-flex items-center gap-1.5 bg-primary px-3 py-1.5 text-xs font-semibold text-primary-foreground"
                >
                  <Plus className="h-3.5 w-3.5" />
                  Create Image
                </button>
              )}
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-4 md:grid-cols-2 lg:grid-cols-3">
              {filteredTemplates.map((tpl) => (
                <div
                  key={tpl.id || tpl.name}
                  className="flex flex-col justify-between border border-border bg-card p-4 space-y-4"
                >
                  <div className="space-y-1.5">
                    <div className="flex items-start justify-between gap-2">
                      <h3 className="truncate text-sm font-semibold text-foreground">{tpl.name}</h3>
                      <span className="shrink-0 border border-border bg-background px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                        {tpl.disk_size_mb ? `${tpl.disk_size_mb} MB` : 'template'}
                      </span>
                    </div>
                    {tpl.description && (
                      <p className="line-clamp-2 text-xs text-muted-foreground">
                        {tpl.description}
                      </p>
                    )}
                    <div className="flex flex-wrap gap-x-3 gap-y-1 pt-1 text-[11px] text-muted-foreground">
                      <span>{tpl.vcpus || 2} vCPU</span>
                      <span>{formatMemory(tpl.memory_mb || 2048)}</span>
                      {tpl.disk_mb ? <span>{Math.round(tpl.disk_mb / 1024)} GB disk</span> : null}
                    </div>
                  </div>

                  <div className="flex items-center gap-2 border-t border-border pt-3">
                    <button
                      type="button"
                      onClick={() => {
                        setLaunchTpl(tpl);
                        setLaunchName(`${tpl.name}-vm`);
                      }}
                      className="inline-flex flex-1 items-center justify-center gap-1.5 bg-primary px-2.5 py-1.5 text-xs font-medium text-primary-foreground hover:opacity-90"
                    >
                      <Play className="h-3 w-3" />
                      Launch
                    </button>
                    <button
                      type="button"
                      onClick={() => setRunJobTpl(tpl)}
                      className="inline-flex items-center gap-1.5 border border-border bg-background px-2.5 py-1.5 text-xs text-foreground hover:bg-muted"
                    >
                      <Zap className="h-3 w-3" />
                      Run Job
                    </button>
                    <button
                      type="button"
                      onClick={() => void handleDeleteTemplate(tpl)}
                      aria-label={`Delete template ${tpl.name}`}
                      className="inline-flex items-center justify-center border border-border bg-background p-1.5 text-muted-foreground hover:border-destructive/40 hover:text-destructive"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}

          {/* Available Base Images */}
          {images.length > 0 && (
            <div className="space-y-2">
              <h2 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                Base Images ({images.length})
              </h2>
              <div className="overflow-x-auto border border-border bg-card">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-border bg-muted/40 text-[11px] text-muted-foreground">
                    <tr>
                      <th className="px-3 py-2 font-medium">Name</th>
                      <th className="px-3 py-2 font-medium">Type</th>
                      <th className="px-3 py-2 font-medium">Size</th>
                      <th className="px-3 py-2 font-medium text-right">Action</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border">
                    {images.map((img) => {
                      const imgName = img.name || img.id;
                      return (
                        <tr key={img.id || imgName} className="hover:bg-muted/20">
                          <td className="px-3 py-2 font-mono text-foreground">{imgName}</td>
                          <td className="px-3 py-2 text-muted-foreground">
                            {img.kind === 'base' ? 'Base OS' : 'Custom'}
                          </td>
                          <td className="px-3 py-2 text-muted-foreground">
                            <span className="inline-flex items-center gap-1">
                              <HardDrive className="h-3 w-3" />
                              {img.size_mb ? `${img.size_mb} MB` : '—'}
                            </span>
                          </td>
                          <td className="px-3 py-2 text-right">
                            <button
                              type="button"
                              onClick={() => {
                                setBuilderInitial({ base_image: imgName });
                                setActiveTab('create');
                              }}
                              className="text-xs text-primary hover:underline"
                            >
                              Customize
                            </button>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            </div>
          )}
        </div>
      )}

      {/* Builds Tab */}
      {activeTab === 'builds' && (
        <div className="grid grid-cols-1 gap-6 lg:grid-cols-5">
          <div className="lg:col-span-2 space-y-3">
            {jobsError && (
              <div
                role="alert"
                className="flex items-start gap-2 border border-destructive/40 bg-destructive/10 p-3 text-xs text-destructive"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                <span>Failed to load builds: {jobsError}</span>
              </div>
            )}

            {filteredJobs.length === 0 ? (
              <div className="border border-dashed border-border bg-card p-8 text-center space-y-2">
                <HistoryIcon className="mx-auto h-7 w-7 text-muted-foreground" />
                <div className="text-sm font-medium text-foreground">No builds found</div>
                <p className="text-xs text-muted-foreground">
                  Start a new image build from the Create Image tab.
                </p>
              </div>
            ) : (
              <div className="divide-y divide-border border border-border bg-card">
                {filteredJobs.map((job) => {
                  const spec = parseJobSpec(job);
                  const res = parseJobResult(job);
                  const targetName = spec.target_template || job.repo_name || job.id;
                  const isSelected = job.id === selectedJobId;
                  const active = isActiveJob(job);

                  return (
                    <div
                      key={job.id}
                      onClick={() => setSelectedJobId(job.id)}
                      className={`cursor-pointer p-3.5 transition-colors hover:bg-muted/40 ${
                        isSelected ? 'bg-muted/60 border-l-2 border-l-primary' : ''
                      }`}
                    >
                      <div className="flex items-start justify-between gap-2">
                        <div className="min-w-0">
                          <div className="truncate text-sm font-medium text-foreground">
                            {targetName}
                          </div>
                          <div className="mt-0.5 flex items-center gap-2 font-mono text-[10px] text-muted-foreground">
                            <span>{job.id.slice(0, 12)}</span>
                            <span>·</span>
                            <span>{spec.image_id || 'ubuntu-24'}</span>
                          </div>
                        </div>
                        {jobStateBadge(job.state)}
                      </div>

                      {job.state === 'failed' && res.error && (
                        <p className="mt-2 line-clamp-2 border-l-2 border-destructive/50 pl-2 text-[11px] text-destructive">
                          {res.error}
                        </p>
                      )}

                      <div className="mt-2.5 flex items-center justify-between gap-2 text-[11px] text-muted-foreground">
                        <span>{job.created_at ? formatRelativeTime(job.created_at) : ''}</span>
                        <div className="flex items-center gap-2">
                          {active ? (
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation();
                                void handleCancelJob(job.id);
                              }}
                              className="text-destructive hover:underline"
                            >
                              Cancel
                            </button>
                          ) : (
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation();
                                handleRetryJob(job);
                              }}
                              className="inline-flex items-center gap-1 text-primary hover:underline"
                            >
                              <RotateCw className="h-3 w-3" />
                              {job.state === 'failed' ? 'Retry' : 'Rebuild'}
                            </button>
                          )}
                        </div>
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </div>

          {/* Live Log Panel */}
          <div className="lg:col-span-3">
            {!selectedJob ? (
              <div className="flex h-full min-h-[320px] flex-col items-center justify-center border border-dashed border-border bg-card p-8 text-center">
                <Terminal className="mb-2 h-8 w-8 text-muted-foreground" />
                <div className="text-sm font-medium text-foreground">Select a build</div>
                <p className="mt-1 text-xs text-muted-foreground">
                  Click any build on the left to inspect its live logs and output.
                </p>
              </div>
            ) : (
              <div className="flex h-full min-h-[420px] flex-col border border-border bg-card">
                <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <Terminal className="h-4 w-4 text-muted-foreground" />
                      <span className="truncate text-sm font-semibold text-foreground">
                        {parseJobSpec(selectedJob).target_template || selectedJob.id}
                      </span>
                      {jobStateBadge(selectedJob.state)}
                    </div>
                  </div>
                  <div className="flex items-center gap-2">
                    <input
                      type="search"
                      value={logFilter}
                      onChange={(e) => setLogFilter(e.target.value)}
                      placeholder="Filter logs…"
                      className="w-36 border border-input bg-background px-2 py-1 text-[11px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                    />
                    <button
                      type="button"
                      onClick={() => setAutoScroll((v) => !v)}
                      className={`border px-2 py-1 text-[11px] ${
                        autoScroll
                          ? 'border-primary/40 bg-primary/10 text-primary'
                          : 'border-border bg-background text-muted-foreground'
                      }`}
                    >
                      Auto-scroll
                    </button>
                    <button
                      type="button"
                      onClick={handleCopyLogs}
                      title="Copy logs"
                      className="border border-border bg-background p-1 text-muted-foreground hover:text-foreground"
                    >
                      <Copy className="h-3.5 w-3.5" />
                    </button>
                    <button
                      type="button"
                      onClick={() => void loadLogs(selectedJob.id)}
                      title="Refresh logs"
                      className="border border-border bg-background p-1 text-muted-foreground hover:text-foreground"
                    >
                      <RefreshCw className={`h-3.5 w-3.5 ${loadingLogs ? 'animate-spin' : ''}`} />
                    </button>
                  </div>
                </div>

                {logsError && (
                  <div className="border-b border-destructive/30 bg-destructive/10 px-4 py-2 text-xs text-destructive">
                    Error loading logs: {logsError}
                  </div>
                )}

                <div
                  ref={logContainerRef}
                  className="max-h-[460px] flex-1 overflow-auto bg-[#0b0d10] p-4 font-mono text-[11px] leading-relaxed text-zinc-200"
                >
                  {filteredLogs.length === 0 ? (
                    <div className="text-zinc-500">
                      {loadingLogs
                        ? 'Loading logs…'
                        : selectedJobIsActive
                          ? 'Waiting for build output…'
                          : 'No log lines recorded for this build.'}
                    </div>
                  ) : (
                    filteredLogs.map((entry, idx) => (
                      <div
                        key={`${entry.seq ?? idx}`}
                        className={entry.stream === 'stderr' ? 'text-amber-300' : 'text-zinc-200'}
                      >
                        {entry.data}
                      </div>
                    ))
                  )}
                </div>
              </div>
            )}
          </div>
        </div>
      )}

      {/* Launch VM Modal */}
      {launchTpl && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
          onClick={() => setLaunchTpl(null)}
        >
          <form
            onSubmit={handleLaunchSubmit}
            onClick={(e) => e.stopPropagation()}
            className="w-full max-w-md space-y-4 border border-border bg-background p-5 shadow-xl"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <h3 className="text-sm font-semibold text-foreground">
                Launch from &ldquo;{launchTpl.name}&rdquo;
              </h3>
              <button
                type="button"
                onClick={() => setLaunchTpl(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <label className="block space-y-1 text-xs">
              <span className="font-medium text-foreground">Sandbox name</span>
              <input
                type="text"
                value={launchName}
                onChange={(e) => setLaunchName(e.target.value)}
                required
                className="w-full border border-input bg-background px-3 py-2 text-sm text-foreground focus:border-primary focus:outline-none"
              />
            </label>
            <label className="flex items-center gap-2 text-xs text-muted-foreground">
              <input
                type="checkbox"
                checked={launchAutoStart}
                onChange={(e) => setLaunchAutoStart(e.target.checked)}
              />
              Start sandbox immediately
            </label>
            <div className="flex justify-end gap-2 pt-2">
              <button
                type="button"
                onClick={() => setLaunchTpl(null)}
                className="border border-border px-3 py-1.5 text-xs text-muted-foreground hover:bg-muted"
              >
                Cancel
              </button>
              <button
                type="submit"
                disabled={launching}
                className="inline-flex items-center gap-1.5 bg-primary px-3 py-1.5 text-xs font-semibold text-primary-foreground disabled:opacity-50"
              >
                {launching ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : null}
                Launch Sandbox
              </button>
            </div>
          </form>
        </div>
      )}

      {/* Run Job Dialog */}
      <RunJobDialog
        open={Boolean(runJobTpl)}
        onOpenChange={(open) => {
          if (!open) setRunJobTpl(null);
        }}
        template={runJobTpl}
      />
    </div>
  );
}
