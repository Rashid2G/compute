export * from './types.generated';

import type {
  HealthResponse,
  ReadyResponse,
  VersionInfo,
} from './types.generated';

export type HealthStatus = HealthResponse;
export type ReadyStatus = ReadyResponse;
export type DaemonVersionInfo = VersionInfo;
