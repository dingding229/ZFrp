import type { Schemas } from '@/api/client'

export type LogLine = Schemas['LogLine']
export type LogChunk = Schemas['LogChunk']

export {
  LEVEL_RANK,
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
  type SessionLogChunk,
  type SessionLogDisplayLine,
  type SessionLogGapItem,
  type SessionLogLine,
  type SubState,
} from './logSession'
