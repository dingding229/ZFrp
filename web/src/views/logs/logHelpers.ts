import type { Schemas } from '@/api/client'

export type LogLine = Schemas['LogLine']
export type LogChunk = Schemas['LogChunk']

export {
  LEVEL_RANK,
  MAX_OVERLAP_PROBE_PAGES,
  UNANCHORED_GAP_TEXT,
  buildDisplayItems,
  buildDisplayLines,
  createLogSession,
  dispatchLogSessionEvent,
  formatLogTime,
  matchesLogFilter,
  normalizeLevel,
  type HistoryRequestKind,
  type LogDisplayItem,
  type LogSegment,
  type LogSessionConfig,
  type LogSessionEffect,
  type LogSessionEvent,
  type LogSessionState,
  type LogSessionTransition,
  type OverlapProbeState,
  type SessionLogChunk,
  type SessionLogDisplayLine,
  type SessionLogGapItem,
  type SessionLogLine,
  type SubState,
} from './logSession'
