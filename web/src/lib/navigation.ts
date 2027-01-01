import {
  ArrowLeftRight,
  Cpu,
  Globe,
  HardDrive,
  KeyRound,
  Layers,
  Network,
  Zap,
  type LucideIcon,
} from 'lucide-react';

export type PageId =
  | 'sandboxes'
  | 'nodes'
  | 'networks'
  | 'volumes'
  | 'jobs'
  | 'artifacts'
  | 'ingress'
  | 'access';

export interface PageMeta {
  id: PageId;
  label: string;
  description: string;
  icon: LucideIcon;
}

export const PAGES: PageMeta[] = [
  {
    id: 'sandboxes',
    label: 'Sandboxes',
    description: 'Cluster capacity overview and declarative microVM/container sandboxes.',
    icon: Layers,
  },
  {
    id: 'nodes',
    label: 'Nodes',
    description: 'Worker hosts, runtime capabilities, capacity, taints, and enrollment tokens.',
    icon: Cpu,
  },
  {
    id: 'networks',
    label: 'Networks',
    description: 'Virtual subnets, VNI topology, egress policies, and active endpoints.',
    icon: Network,
  },
  {
    id: 'volumes',
    label: 'Volumes',
    description: 'Persistent block storage, snapshots, resizing, and sandbox attachments.',
    icon: HardDrive,
  },
  {
    id: 'jobs',
    label: 'Jobs',
    description: 'Bounded ephemeral workloads, retry tracking, and exit codes.',
    icon: Zap,
  },
  {
    id: 'artifacts',
    label: 'Artifacts & Migrations',
    description: 'Content-addressed SHA-256 artifacts and cross-node sandbox migrations.',
    icon: ArrowLeftRight,
  },
  {
    id: 'ingress',
    label: 'Ingress',
    description: 'L7 HTTP/HTTPS ingress routes and L4 port-forward rules.',
    icon: Globe,
  },
  {
    id: 'access',
    label: 'Access & Audit',
    description: 'Programmatic API keys and control-plane audit event history.',
    icon: KeyRound,
  },
];

const ROUTE_ALIASES: Record<string, PageId> = {
  overview: 'sandboxes',
  instances: 'sandboxes',
  dashboard: 'sandboxes',
  workers: 'nodes',
  storage: 'volumes',
  ci: 'jobs',
  migrations: 'artifacts',
  'port-forwards': 'ingress',
  settings: 'access',
  keys: 'access',
  audit: 'access',
};

export function isPageId(value: string): value is PageId {
  return PAGES.some((p) => p.id === value);
}

export function resolvePageId(raw: string): PageId {
  const clean = raw.split('?')[0].replace(/^#\/?/, '').replace(/^\/+|\/+$/g, '').toLowerCase();
  if (isPageId(clean)) return clean;
  if (clean in ROUTE_ALIASES) return ROUTE_ALIASES[clean];
  return 'sandboxes';
}
