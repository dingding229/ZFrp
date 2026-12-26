import type { Schemas } from '@/api/client'

export type LogLine = Schemas['LogLine']
export type LogChunk = Schemas['LogChunk']

export {
  SNAPSHOT_MAX_DELAY_MS,
  SNAPSHOT_MIN_DELAY_MS,
  buildDisplayLines,
  createLogSession,
  dispatchLogSessionEvent,
  formatLogTime,
  matchesLogFilter,
  normalizeLevel,
  type HistoryListState,
  type InFlightSnapshot,
  type LogDisplayItem,
  type LogSessionConfig,
  type LogSessionEffect,
  type LogSessionEvent,
  type LogSessionState,
  type LogSessionTransition,
  type PendingLiveEntry,
  type SessionLogChunk,
  type SessionLogDisplayLine,
  type SessionLogGapItem,
  type SessionLogLine,
  type SubState,
  type ViewMode,
} from './logSession'
