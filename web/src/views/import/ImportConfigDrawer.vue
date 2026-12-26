<script setup lang="ts">
import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  CheckCircle2,
  Crosshair,
  FileText,
  HelpCircle,
  RefreshCw,
  ShieldAlert,
  Upload,
} from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NCheckbox,
  NDescriptions,
  NDescriptionsItem,
  NDrawer,
  NDrawerContent,
  NEmpty,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NSelect,
  NSpace,
  NSpin,
  NStep,
  NSteps,
  NTag,
  type SelectOption,
} from 'naive-ui'
import { computed, nextTick, onUnmounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { ApiError } from '@/api/client'
import { ConfirmDialog, ErrorAlert } from '@/components'
import { useViewport } from '@/composables/useViewport'
import { registerImportStatusProvider } from '@/utils/draftGuard'
import {
  ConfigImportRejectedError,
  confirmConfigImport,
  listImportFrps,
  listImportNodes,
  previewConfigImport,
  type ConfigImportCreated,
  type ConfigImportFormat,
  type ConfigImportIssue,
  type ConfigImportKind,
  type ConfigImportPreview,
  type ConfigImportRequest,
  type ConfigImportTunnelItem,
  type ImportFrpsItem,
  type ImportNodeItem,
} from './importApi'
import {
  areImportPreviewParamsConsistent,
  buildConfigImportRequest,
  buildPreviewFieldRows,
  canProceedFromStep1State,
  canProceedFromStep2State,
  canProceedFromStep3State,
  canSubmitImportConfirmState,
  classifyImportConfirmError,
  countBlockingIssues,
  createEmptyImportDraft,
  createPreviewCoordinator,
  decodeStrictUtf8Bytes,
  extractStep1ParseIssues,
  formatIncompleteNodesWarning,
  formatImportIssueMessage,
  formatNonSecretValue,
  getEffectiveFrpsId,
  groupImportIssues,
  hasUncommittedImportState,
  invalidateDraftSource,
  ISSUE_GROUP_META,
  ISSUE_GROUP_ORDER,
  MAX_IMPORT_BYTES,
  supportsAutoRemotePort,
  validateImportConfigText,
  validateSelectedEntryEdits,
  type ImportIssueGroupKey,
  type NormalizedImportIssue,
} from './importLogic'

const props = withDefaults(
  defineProps<{
    show: boolean
    defaultEntry?: 'devices' | 'frps'
  }>(),
  {
    defaultEntry: 'devices',
  },
)

const emit = defineEmits<{
  'update:show': [value: boolean]
  imported: [result: ConfigImportCreated]
}>()

const router = useRouter()
const { isMobile } = useViewport()

const draft = reactive(createEmptyImportDraft(props.defaultEntry))
const drawerSessionId = ref(1)
const fileInputRef = ref<HTMLInputElement | null>(null)
const fileReadError = ref('')

// 设备与 frps 选项
const resourcesLoading = ref(false)
const nodesError = ref<unknown>(null)
const frpsError = ref<unknown>(null)
const nodesIncompleteMessage = ref('')
const nodes = ref<ImportNodeItem[]>([])
const frpsList = ref<ImportFrpsItem[]>([])

// 预览状态（previewPending 在防抖等待和请求期间均为 true，防止抢先点下一步/提交）
const previewPending = ref(false)
const previewLoading = ref(false)
const previewError = ref<unknown>(null)
const previewRejectedIssues = ref<ConfigImportIssue[]>([])
const previewData = ref<ConfigImportPreview | null>(null)

// 定位状态（仅记录行号、字段名与条目索引，绝不渲染或留存原文片段）
const highlightedLine = ref<number | null>(null)
const highlightedField = ref('')
const highlightedEntryIndex = ref<number | null>(null)

// 确认提交状态
const confirming = ref(false)
const confirmResult = ref<ConfigImportCreated | null>(null)
const confirmResolvedKind = ref<'frps' | 'frpc'>('frpc')
const completedSkippedSummary = ref<{ unimportedCount: number; unimportedFields: string[] }>({
  unimportedCount: 0,
  unimportedFields: [],
})
const confirmRejectedError = ref<unknown>(null)
const confirmRejectedIssues = ref<ConfigImportIssue[]>([])
const confirmRejectedFields = ref<Array<{ field: string; message: string }>>([])
const confirmUncertainMessage = ref('')
const confirmUncertainLocked = ref(false)

// 关闭确认与结果待确认核对跳转 / 解锁重试弹窗
const discardConfirmOpen = ref(false)
const restartConfirmOpen = ref(false)
const uncertainNavTarget = ref<'frps' | 'devices' | 'tunnels' | null>(null)

interface PreviewTaskParams {
  req: ConfigImportRequest
  expectedVersion: number
  expectedSessionId: number
}

const previewCoordinator = createPreviewCoordinator<PreviewTaskParams, ConfigImportPreview>({
  delayMs: 250,
  execute: ({ req }, signal) => previewConfigImport(req, signal),
  onStart: (_seq, params) => {
    if (
      !canProceedAsyncSource(params)
    ) {
      return
    }
    previewLoading.value = true
    previewError.value = null
    previewRejectedIssues.value = []
  },
  onSuccess: (res, _seq, params) => {
    if (!canProceedAsyncSource(params)) {
      return
    }
    previewRejectedIssues.value = []
    previewData.value = res
    draft.previewVersion = params.expectedVersion
    if (res.kind === 'frps' && !draft.publicHost) {
      const parsedHost = res.instance?.fields?.public_host
      if (typeof parsedHost === 'string' && parsedHost) {
        draft.publicHost = parsedHost
      }
    }
    if (res.kind === 'frpc' && !draft.frpsId && res.suggested_frps_id) {
      draft.autoSuggestedFrpsId = res.suggested_frps_id
    }
    if (
      draft.step >= 2 &&
      (!res.kind || extractStep1ParseIssues(res, []).length > 0)
    ) {
      previewPending.value = false
      draft.step = 1
      return
    }
    // 识别出真实 kind 后，若当前实际提交参数（frps_id / public_host / bind_port 等）与刚才发出的预览不一致，
    // 自动补发一次参数完全对齐的预览，确保预览告警与最终提交使用相同参数
    const reconciledReq = buildConfigImportRequest(draft, res)
    if (!areImportPreviewParamsConsistent(params.req, reconciledReq, res.kind)) {
      void schedulePreview(true)
      return
    }
    previewPending.value = false
  },
  onError: (err, _seq, params) => {
    if (!canProceedAsyncSource(params)) {
      return
    }
    previewPending.value = false
    previewError.value = err
    if (err instanceof ConfigImportRejectedError) {
      previewRejectedIssues.value = err.issues
    }
    const is422 =
      (err instanceof ConfigImportRejectedError || err instanceof ApiError) &&
      err.status === 422
    if (is422) {
      // 预览 422（例如 TOML 结构超限）：作废旧预览与条目编辑，保留已填文本并回到第 1 步展示原因
      previewData.value = null
      draft.previewVersion = null
      draft.itemEdits = {}
      draft.autoSuggestedFrpsId = null
      draft.step = 1
    }
  },
  onSettled: (_seq, params) => {
    if (!canProceedAsyncSource(params)) {
      return
    }
    previewLoading.value = false
  },
})

function canProceedAsyncSource(params: { expectedVersion: number; expectedSessionId: number }): boolean {
  return (
    params.expectedVersion === draft.sourceVersion &&
    params.expectedSessionId === drawerSessionId.value
  )
}

const FORMAT_OPTIONS: SelectOption[] = [
  { label: '自动识别（推荐）', value: 'auto' },
  { label: 'TOML（新版 .toml）', value: 'toml' },
  { label: 'INI（传统 .ini）', value: 'ini' },
  { label: 'YAML（.yaml/.yml）', value: 'yaml' },
  { label: 'JSON（.json）', value: 'json' },
]

const KIND_OPTIONS: SelectOption[] = [
  { label: '自动识别（推荐）', value: 'auto' },
  { label: 'frps（服务端）', value: 'frps' },
  { label: 'frpc（客户端）', value: 'frpc' },
]

const resolvedKind = computed<'frps' | 'frpc'>(() => {
  if (draft.kind !== 'auto') return draft.kind
  if (previewData.value?.kind) return previewData.value.kind
  return props.defaultEntry === 'frps' ? 'frps' : 'frpc'
})

const textValidation = computed(() =>
  validateImportConfigText(draft.rawText, draft.fileSizeBytes > 0 ? draft.fileSizeBytes : null),
)

const groupedIssues = computed(() => groupImportIssues(previewData.value?.issues))
const blockingIssueCount = computed(() => countBlockingIssues(groupedIssues.value))

// 第 1 步需展示的解析/语法阻断问题（422 issues，或预览中的语法/解析错误或未识别类型）
const step1ParseIssues = computed<ConfigImportIssue[]>(() =>
  extractStep1ParseIssues(previewData.value, previewRejectedIssues.value),
)

const instanceFieldRows = computed(() =>
  buildPreviewFieldRows(previewData.value?.instance?.fields, previewData.value?.secrets_set),
)

const proxyEntries = computed(() =>
  (previewData.value?.tunnels ?? []).filter((item) => item.kind === 'proxy'),
)
const visitorEntries = computed(() =>
  (previewData.value?.tunnels ?? []).filter((item) => item.kind === 'visitor'),
)
const importableProxyCount = computed(() => proxyEntries.value.filter((e) => e.importable).length)
const importableVisitorCount = computed(
  () => visitorEntries.value.filter((e) => e.importable).length,
)

const entryEditErrors = computed(() => validateSelectedEntryEdits(draft, previewData.value))
const hasEntryEditErrors = computed(() => Object.keys(entryEditErrors.value).length > 0)

const currentSkippedSummary = computed(() => {
  const entries = previewData.value?.tunnels ?? []
  let unimportedCount = 0
  for (const entry of entries) {
    if (!entry.importable) {
      unimportedCount += 1
      continue
    }
    const edit = draft.itemEdits[entry.index]
    const selected = edit?.selected ?? true
    if (!selected) {
      unimportedCount += 1
    }
  }

  const fieldNames = new Set<string>()
  for (const issue of [...groupedIssues.value.unsupported, ...groupedIssues.value.ignored]) {
    const label = issue.field ? `${issue.field}（${issue.message}）` : issue.message
    if (label) fieldNames.add(label)
  }

  return {
    unimportedCount,
    unimportedFields: [...fieldNames],
  }
})

const hasTokenReplaced = computed(() =>
  (previewData.value?.issues ?? []).some((i) => i.code === 'token_replaced'),
)
const hasTokenChanged = computed(() =>
  (previewData.value?.issues ?? []).some((i) => i.code === 'token_changed'),
)

const confirmBlockingIssues = computed(() =>
  confirmRejectedIssues.value.filter((i) => i.severity === 'error' || i.severity === 'conflict'),
)
const confirmNoticeIssues = computed(() =>
  confirmRejectedIssues.value.filter((i) => i.severity !== 'error' && i.severity !== 'conflict'),
)

const nodeOptions = computed<SelectOption[]>(() => {
  const expectedRole = resolvedKind.value
  const sorted = [...nodes.value].sort((a, b) => {
    const aFit = a.role === expectedRole || a.role === 'hybrid' ? 0 : 1
    const bFit = b.role === expectedRole || b.role === 'hybrid' ? 0 : 1
    if (aFit !== bFit) return aFit - bFit
    if (a.online !== b.online) return a.online ? -1 : 1
    return a.name.localeCompare(b.name)
  })
  return sorted.map((n) => ({
    value: n.id,
    label: `${n.name}（${n.role} · ${n.online ? '在线' : '离线'}）`,
  }))
})

const frpsOptions = computed<SelectOption[]>(() => {
  const candidates = previewData.value?.frps_candidates ?? []
  const suggestedId = draft.autoSuggestedFrpsId ?? previewData.value?.suggested_frps_id ?? null

  const merged = new Map<string, { id: string; name: string; public_host: string; port: number }>()
  for (const c of candidates) {
    merged.set(c.id, c)
  }
  for (const f of frpsList.value) {
    if (!merged.has(f.id)) {
      merged.set(f.id, {
        id: f.id,
        name: f.name ?? f.id,
        public_host: f.public_host ?? '',
        port: f.bind_port ?? 0,
      })
    }
  }

  const candidateIds = new Set(candidates.map((c) => c.id))
  const sorted = [...merged.values()].sort((a, b) => {
    const aScore = a.id === suggestedId ? 0 : candidateIds.has(a.id) ? 1 : 2
    const bScore = b.id === suggestedId ? 0 : candidateIds.has(b.id) ? 1 : 2
    if (aScore !== bScore) return aScore - bScore
    return a.name.localeCompare(b.name)
  })

  return sorted.map((item) => {
    const prefix =
      item.id === suggestedId
        ? '【推荐】'
        : candidateIds.has(item.id)
          ? '【候选匹配】'
          : ''
    return {
      value: item.id,
      label: `${prefix}${item.name}（${item.public_host}:${item.port}）`,
    }
  })
})

function isPortEditableEntry(entry: ConfigImportTunnelItem): boolean {
  return supportsAutoRemotePort(entry) || entry.kind === 'visitor'
}

function getEffectiveEntryState(entry: ConfigImportTunnelItem): {
  selected: boolean
  name: string
  port: number | null
} {
  const edit = draft.itemEdits[entry.index]
  const rawName = typeof entry.fields?.name === 'string' ? entry.fields.name : ''
  const defaultPort =
    entry.kind === 'visitor'
      ? typeof entry.fields?.bind_port === 'number'
        ? entry.fields.bind_port
        : null
      : typeof entry.fields?.remote_port === 'number'
        ? entry.fields.remote_port
        : null

  return {
    selected: entry.importable ? (edit?.selected ?? true) : false,
    name: edit?.name !== undefined ? edit.name : rawName,
    port: edit?.port !== undefined ? edit.port : defaultPort,
  }
}

/**
 * 源码版本唯一失效入口：所有原文变更、第 1/2 步格式与类型修改、选文件及关闭抽屉都经过此入口。
 * 清除预览、条目修改、勾选、自动匹配的 frps，并作废在途预览与文件读取结果。
 */
function invalidateSourceVersion() {
  invalidateDraftSource(draft)
  previewCoordinator.reset()
  previewPending.value = false
  previewLoading.value = false
  previewData.value = null
  previewError.value = null
  previewRejectedIssues.value = []
  highlightedLine.value = null
  highlightedField.value = ''
  highlightedEntryIndex.value = null
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []
}

function schedulePreview(immediate = false): Promise<ConfigImportPreview | null> {
  if (!textValidation.value.ok || draft.fileReading) return Promise.resolve(null)
  previewPending.value = true
  const req = buildConfigImportRequest(draft, previewData.value)
  return previewCoordinator.schedule(
    {
      req,
      expectedVersion: draft.sourceVersion,
      expectedSessionId: drawerSessionId.value,
    },
    { immediate },
  )
}

async function loadPanelResources() {
  const sessionAtStart = drawerSessionId.value
  resourcesLoading.value = true
  nodesError.value = null
  frpsError.value = null
  nodesIncompleteMessage.value = ''

  const [nodesOutcome, frpsOutcome] = await Promise.allSettled([
    listImportNodes(),
    listImportFrps(),
  ])

  if (sessionAtStart !== drawerSessionId.value) return

  if (nodesOutcome.status === 'fulfilled') {
    nodes.value = nodesOutcome.value.items
    nodesIncompleteMessage.value = formatIncompleteNodesWarning(nodesOutcome.value)
  } else {
    nodes.value = []
    nodesError.value = nodesOutcome.reason
  }

  if (frpsOutcome.status === 'fulfilled') {
    frpsList.value = frpsOutcome.value
  } else {
    // 刷新失败时立即清掉旧缓存选项，防止误选过期服务端
    frpsList.value = []
    frpsError.value = frpsOutcome.reason
  }

  resourcesLoading.value = false
}

function triggerFilePicker() {
  fileInputRef.value?.click()
}

async function handleFileSelect(event: Event) {
  fileReadError.value = ''
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (!file) return

  // 立即通过唯一失效入口升版并清除旧状态，避免旧预览或旧读取混用
  invalidateSourceVersion()
  const expectedVersion = draft.sourceVersion
  const expectedSessionId = drawerSessionId.value

  if (file.size > MAX_IMPORT_BYTES) {
    fileReadError.value = `文件大小 ${(file.size / 1024).toFixed(1)} KiB 超过 1 MiB 上限`
    return
  }

  draft.fileReading = true
  try {
    const buffer = await file.arrayBuffer()
    if (!canProceedAsyncSource({ expectedVersion, expectedSessionId })) {
      return
    }
    const decoded = decodeStrictUtf8Bytes(buffer)
    if (!decoded.ok) {
      draft.fileReading = false
      fileReadError.value = decoded.error
      return
    }
    const check = validateImportConfigText(decoded.text, file.size)
    if (!check.ok) {
      draft.fileReading = false
      fileReadError.value = check.error
      return
    }
    draft.fileName = file.name
    draft.fileSizeBytes = file.size
    draft.rawText = decoded.text
    draft.fileReading = false
  } catch {
    if (!canProceedAsyncSource({ expectedVersion, expectedSessionId })) {
      return
    }
    draft.fileReading = false
    fileReadError.value = '读取文件文本失败，请确认文件为 UTF-8 纯文本配置'
  }
}

function handleTextChange(val: string) {
  fileReadError.value = ''
  invalidateSourceVersion()
  draft.rawText = val
  if (!val) {
    draft.fileName = ''
    draft.fileSizeBytes = 0
  } else {
    draft.fileSizeBytes = 0
  }
}

function clearRawInput() {
  draft.rawText = ''
  draft.fileName = ''
  draft.fileSizeBytes = 0
  fileReadError.value = ''
  invalidateSourceVersion()
}

function updateEntryEdit(
  entry: ConfigImportTunnelItem,
  patch: { selected?: boolean; name?: string; port?: number | null },
) {
  const current = getEffectiveEntryState(entry)
  draft.itemEdits = {
    ...draft.itemEdits,
    [entry.index]: {
      selected: patch.selected ?? current.selected,
      name: patch.name !== undefined ? patch.name : current.name,
      port: patch.port !== undefined ? patch.port : current.port,
    },
  }
  void schedulePreview(false)
}

function onFormatChange(val: string) {
  draft.format = val as ConfigImportFormat
  invalidateSourceVersion()
}

function onKindChange(val: string) {
  draft.kind = val as ConfigImportKind
  invalidateSourceVersion()
}

function onStep2FormatChange(val: string) {
  draft.format = val as ConfigImportFormat
  invalidateSourceVersion()
  void schedulePreview(false)
}

function onStep2KindChange(val: string) {
  draft.kind = val as ConfigImportKind
  invalidateSourceVersion()
  void schedulePreview(false)
}

function onNodeChange(val: string | null) {
  draft.nodeId = val
  void schedulePreview(false)
}

function onFrpsChange(val: string | null) {
  // 手动选择与自动匹配分开记录；主动清空时两者一并清除
  draft.frpsId = val
  draft.autoSuggestedFrpsId = null
  void schedulePreview(false)
}

function onPublicHostChange(val: string) {
  draft.publicHost = val
  void schedulePreview(false)
}

function onInstanceNameChange(val: string) {
  draft.instanceName = val
  void schedulePreview(false)
}

function onBindPortChange(val: number | null) {
  draft.bindPort = val
  void schedulePreview(false)
}

function findEntryTitleByIndex(index: number): string {
  const entry = previewData.value?.tunnels.find((t) => t.index === index)
  if (!entry) return `条目 #${index + 1}`
  const name = typeof entry.fields?.name === 'string' && entry.fields.name ? entry.fields.name : `#${index + 1}`
  return `${entry.kind === 'visitor' ? '访问端' : '隧道'} ${name}`
}

async function locateIssue(issue: NormalizedImportIssue) {
  highlightedLine.value = issue.line
  highlightedField.value = issue.field
  highlightedEntryIndex.value = issue.index
  await nextTick()
  if (issue.index !== null) {
    const el = document.getElementById(`import-entry-${issue.index}`)
    el?.scrollIntoView({ behavior: 'smooth', block: 'center' })
  } else if (issue.line || issue.field) {
    const locEl = document.getElementById('import-locate-banner')
    locEl?.scrollIntoView({ behavior: 'smooth', block: 'center' })
  }
}

const step2Valid = computed(() => {
  if (!draft.nodeId) return false
  if (resolvedKind.value === 'frps' && !draft.publicHost.trim()) return false
  if (
    resolvedKind.value === 'frpc' &&
    !getEffectiveFrpsId(draft) &&
    !previewData.value?.suggested_frps_id
  ) {
    return false
  }
  return true
})

const canProceedStep1 = computed(() =>
  canProceedFromStep1State({
    textOk: textValidation.value.ok,
    fileReading: draft.fileReading,
    previewLoading: previewLoading.value,
  }),
)

const canProceedStep2 = computed(() =>
  canProceedFromStep2State({
    sourceVersion: draft.sourceVersion,
    previewVersion: draft.previewVersion,
    fileReading: draft.fileReading,
    step2Valid: step2Valid.value,
    previewData: previewData.value,
    previewPending: previewPending.value,
    previewLoading: previewLoading.value,
    previewError: previewError.value,
  }),
)

const canProceedStep3 = computed(() =>
  canProceedFromStep3State({
    sourceVersion: draft.sourceVersion,
    previewVersion: draft.previewVersion,
    fileReading: draft.fileReading,
    step2Valid: step2Valid.value,
    previewData: previewData.value,
    previewPending: previewPending.value,
    previewLoading: previewLoading.value,
    previewError: previewError.value,
    hasEntryEditErrors: hasEntryEditErrors.value,
    blockingIssueCount: blockingIssueCount.value,
  }),
)

const canSubmitConfirm = computed(() =>
  canSubmitImportConfirmState({
    sourceVersion: draft.sourceVersion,
    previewVersion: draft.previewVersion,
    fileReading: draft.fileReading,
    confirming: confirming.value,
    confirmUncertainLocked: confirmUncertainLocked.value,
    step2Valid: step2Valid.value,
    previewData: previewData.value,
    previewPending: previewPending.value,
    previewLoading: previewLoading.value,
    previewError: previewError.value,
    hasEntryEditErrors: hasEntryEditErrors.value,
    blockingIssueCount: blockingIssueCount.value,
    acknowledgedRisk: draft.acknowledgedRisk,
  }),
)

async function goNextFromStep1() {
  if (!canProceedStep1.value) {
    if (!textValidation.value.ok) {
      fileReadError.value = textValidation.value.error
    }
    return
  }
  const versionAtClick = draft.sourceVersion
  const sessionAtClick = drawerSessionId.value
  const res = await schedulePreview(true)
  if (!canProceedAsyncSource({ expectedVersion: versionAtClick, expectedSessionId: sessionAtClick })) {
    return
  }
  // 第 1 步遇到语法/解析错误或未能识别配置类型时停留在第 1 步直接展示原因
  if (!res || !res.kind || extractStep1ParseIssues(res, previewRejectedIssues.value).length > 0) {
    return
  }
  draft.step = 2
}

function goNextFromStep2() {
  if (!canProceedStep2.value) return
  draft.step = 3
}

function goNextFromStep3() {
  if (!canProceedStep3.value) return
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []
  // 若结果已处于待确认锁定状态，返回后再次进入第 4 步绝不能清除锁定
  draft.step = 4
}

async function submitConfirm() {
  if (!canSubmitConfirm.value || confirming.value || !draft.nodeId) return
  const versionAtSubmit = draft.sourceVersion
  const sessionAtSubmit = drawerSessionId.value
  confirming.value = true
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []

  const req = buildConfigImportRequest(draft, previewData.value, { requireTunnelsArray: true })
  const payload = {
    ...req,
    node_id: draft.nodeId,
  }
  const kindBeforeReset = resolvedKind.value
  const skippedBeforeReset = { ...currentSkippedSummary.value }

  try {
    const result = await confirmConfigImport(payload)
    if (
      !canProceedAsyncSource({ expectedVersion: versionAtSubmit, expectedSessionId: sessionAtSubmit })
    ) {
      return
    }
    confirmResult.value = result
    confirmResolvedKind.value = kindBeforeReset
    completedSkippedSummary.value = skippedBeforeReset
    // 仅在 201 且结构完整、desired_state === stopped 时才进入完成页并清空敏感原文
    draft.rawText = ''
    draft.fileName = ''
    draft.fileSizeBytes = 0
    draft.acknowledgedRisk = false
    draft.step = 5
    emit('imported', result)
  } catch (err) {
    if (sessionAtSubmit !== drawerSessionId.value) {
      return
    }
    const classified = classifyImportConfirmError(err)
    if (classified.kind === 'uncertain') {
      confirmUncertainLocked.value = true
      confirmUncertainMessage.value = classified.message
    } else {
      confirmRejectedError.value = err
      confirmRejectedIssues.value = classified.issues
      confirmRejectedFields.value = classified.fields
    }
  } finally {
    confirming.value = false
  }
}

function confirmRestartAfterUncertainVerification() {
  restartConfirmOpen.value = false
  confirmUncertainLocked.value = false
  confirmUncertainMessage.value = ''
  invalidateSourceVersion()
  draft.step = 1
}

function clearSecrets() {
  drawerSessionId.value += 1
  invalidateSourceVersion()
  Object.assign(draft, createEmptyImportDraft(props.defaultEntry))
  fileReadError.value = ''
  confirming.value = false
  confirmResult.value = null
  completedSkippedSummary.value = { unimportedCount: 0, unimportedFields: [] }
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []
  confirmUncertainMessage.value = ''
  confirmUncertainLocked.value = false
  discardConfirmOpen.value = false
  restartConfirmOpen.value = false
  uncertainNavTarget.value = null
}

function getLeaveGuardMessage(): string | null {
  if (!props.show) return null
  if (confirming.value) {
    return '导入请求正在提交中，此时离开可能导致无法确认是否已创建。确定仍要离开当前页面吗？'
  }
  if (confirmUncertainLocked.value) {
    return '本次导入结果尚待确认（可能已在面板创建），离开将清空当前配置并丢失核对现场，请先前往列表核对。确定要离开吗？'
  }
  if (hasUncommittedImportState(draft)) {
    return '导入抽屉中有未提交的配置原文，离开页面将立即清空内容。确定离开吗？'
  }
  return null
}

function hasUncommitted(): boolean {
  return Boolean(getLeaveGuardMessage())
}

const discardDialogMeta = computed(() => {
  if (confirmUncertainLocked.value) {
    return {
      title: '结果待确认：确定放弃并关闭吗？',
      description:
        '本次导入结果尚未确认，面板可能已创建实例。关闭后将立即清空当前配置原文与核对提示；建议先前往列表核对，确认没有创建后再关闭。',
      confirmText: '确认放弃并清空',
      cancelText: '返回核对',
    }
  }
  return {
    title: '确认放弃未提交的配置？',
    description:
      '关闭后将立即清空当前粘贴或读取的配置原文（包含口令与修改记录），确定要离开吗？',
    confirmText: '放弃并清空',
    cancelText: '继续编辑',
  }
})

function handleDrawerUpdateShow(nextOpen: boolean) {
  if (nextOpen) {
    emit('update:show', true)
    return
  }
  if (confirming.value) return
  if (hasUncommittedImportState(draft)) {
    discardConfirmOpen.value = true
    return
  }
  clearSecrets()
  emit('update:show', false)
}

function confirmDiscardAndClose() {
  clearSecrets()
  emit('update:show', false)
}

function requestUncertainListNav(target: 'frps' | 'devices' | 'tunnels') {
  uncertainNavTarget.value = target
}

function openUncertainTargetInNewTab() {
  if (!uncertainNavTarget.value) return
  const target = uncertainNavTarget.value
  const loc =
    target === 'frps'
      ? { name: 'frps' }
      : target === 'devices'
        ? { name: 'devices', query: { tab: 'frpc' } }
        : { name: 'tunnels' }
  const resolved = router.resolve(loc)
  window.open(resolved.href, '_blank', 'noopener')
  uncertainNavTarget.value = null
}

async function confirmClearAndNavigateUncertain() {
  const target = uncertainNavTarget.value
  if (!target) return
  uncertainNavTarget.value = null
  await navigateAfterImport(target)
}

async function navigateAfterImport(target: 'instance' | 'tunnels' | 'visitors' | 'frps' | 'devices') {
  const res = confirmResult.value
  const kind = confirmResolvedKind.value
  clearSecrets()
  emit('update:show', false)

  if (target === 'instance') {
    if (kind === 'frps') {
      await router.push({ name: 'frps' })
    } else {
      await router.push({ name: 'devices', query: { tab: 'frpc' } })
    }
    return
  }
  if (target === 'frps') {
    await router.push({ name: 'frps' })
    return
  }
  if (target === 'devices') {
    await router.push({ name: 'devices', query: { tab: 'frpc' } })
    return
  }
  if (target === 'visitors') {
    await router.push({ name: 'tunnels', query: { tab: 'visitors' } })
    return
  }
  await router.push({
    name: 'tunnels',
    query: res?.instance_id && kind === 'frpc' ? { frpc_id: res.instance_id } : undefined,
  })
}

function handleBeforeUnload(event: BeforeUnloadEvent) {
  if (!hasUncommitted()) return
  event.preventDefault()
  event.returnValue = ''
}

watch(
  () => props.show,
  (open, prevOpen) => {
    if (open) {
      draft.entry = props.defaultEntry
      void loadPanelResources()
    } else if (prevOpen) {
      clearSecrets()
    }
  },
  { immediate: true },
)

watch(
  () => [props.show, hasUncommittedImportState(draft)] as const,
  ([open, dirty]) => {
    if (open && dirty) {
      window.addEventListener('beforeunload', handleBeforeUnload)
    } else {
      window.removeEventListener('beforeunload', handleBeforeUnload)
    }
  },
  { immediate: true },
)

const unregisterImportStatus = registerImportStatusProvider(() => {
  if (!props.show) return 'none'
  if (confirming.value) return 'submitting'
  if (confirmUncertainLocked.value) return 'uncertain'
  if (hasUncommittedImportState(draft)) return 'draft'
  return 'none'
})

onUnmounted(() => {
  unregisterImportStatus()
  window.removeEventListener('beforeunload', handleBeforeUnload)
  clearSecrets()
})

defineExpose({
  clearSecrets,
  hasUncommitted,
  getLeaveGuardMessage,
})
</script>

<template>
  <NDrawer
    :show="show"
    :width="isMobile ? '100%' : 'min(900px, calc(100vw - 32px))'"
    :mask-closable="!confirming"
    :close-on-esc="!confirming"
    aria-label="导入现有 frp 配置"
    @update:show="handleDrawerUpdateShow"
  >
    <NDrawerContent
      title="导入现有 frp 配置"
      :closable="!confirming"
      body-content-style="padding: 16px"
    >
      <div class="import-drawer-body">
        <NSteps
          :current="draft.step"
          :vertical="isMobile"
          size="small"
          class="import-steps"
        >
          <NStep title="提供配置" description="粘贴或选择单文件" />
          <NStep title="选择目标" description="设备与对接设置" />
          <NStep title="预览核对" description="调整条目与问题分组" />
          <NStep title="确认导入" description="停进程说明与确认" />
          <NStep title="导入完成" description="跳转实例与隧道" />
        </NSteps>

        <NAlert
          v-if="confirmUncertainLocked && draft.step < 4"
          type="warning"
          title="上次确认结果待确认：已锁定重复提交"
        >
          <p class="confirm-alert-text">
            {{ confirmUncertainMessage }} 返回、修改选项或切换步骤不会解锁提交。
          </p>
          <NSpace wrap>
            <NButton size="small" type="primary" @click="draft.step = 4">
              前往核对列表
            </NButton>
            <NButton size="small" secondary @click="restartConfirmOpen = true">
              已核对，没有创建
            </NButton>
          </NSpace>
        </NAlert>

        <!-- Step 1: 粘贴文本或选择文件 -->
        <section v-if="draft.step === 1" class="import-step-section">
          <NAlert type="info" title="导入读取边界说明">
            仅读取当前单个文本配置文件的内容（上限 1 MiB）；<strong>不会执行 Go 模板语法（如 <span v-pre class="mono">{{ ... }}</span>）</strong>，也<strong>不会读取 <span class="mono">includes</span> 等引用的其他外部文件</strong>。配置原文仅保留于当前页面内存，不写入地址、日志或本地存储。
          </NAlert>

          <input
            ref="fileInputRef"
            type="file"
            accept=".toml,.ini,.yaml,.yml,.json,.conf,.txt,*/*"
            class="sr-only"
            aria-label="选择 frp 配置文件"
            @change="handleFileSelect"
          />

          <div class="import-toolbar">
            <NSpace wrap>
              <NButton type="primary" secondary @click="triggerFilePicker">
                <template #icon>
                  <NIcon :component="Upload" aria-hidden="true" />
                </template>
                选择配置文件（≤ 1 MiB）
              </NButton>
              <NButton v-if="draft.rawText || draft.fileName" quaternary @click="clearRawInput">
                清空配置文本
              </NButton>
            </NSpace>
            <span v-if="draft.fileName" class="import-file-pill mono">
              <NIcon :component="FileText" :size="14" aria-hidden="true" />
              {{ draft.fileName }}
            </span>
          </div>

          <div class="import-mode-grid">
            <div class="import-field">
              <label for="import-format-select" class="import-field-label">配置格式</label>
              <NSelect
                id="import-format-select"
                :value="draft.format"
                :options="FORMAT_OPTIONS"
                @update:value="onFormatChange"
              />
            </div>
            <div class="import-field">
              <label for="import-kind-select" class="import-field-label">配置类型</label>
              <NSelect
                id="import-kind-select"
                :value="draft.kind"
                :options="KIND_OPTIONS"
                @update:value="onKindChange"
              />
            </div>
          </div>

          <div class="import-field">
            <label for="import-raw-textarea" class="import-field-label">
              配置原文（frps / frpc）
            </label>
            <NInput
              :value="draft.rawText"
              type="textarea"
              :rows="9"
              placeholder="在此粘贴 frps.toml / frpc.toml / .ini 配置全文，或点击上方按钮选取本地文件…"
              class="mono"
              :input-props="{ id: 'import-raw-textarea', autocomplete: 'off', spellcheck: false }"
              @update:value="handleTextChange"
            />
          </div>

          <NAlert v-if="draft.fileReading" type="info">
            正在读取所选配置文件内容，读取完成前暂不可继续下一步…
          </NAlert>

          <NAlert v-if="fileReadError" type="error">{{ fileReadError }}</NAlert>

          <ErrorAlert
            v-if="previewError && step1ParseIssues.length === 0"
            :error="previewError"
            title="配置内容未能通过预扫描"
            retryable
            @retry="() => void goNextFromStep1()"
          />

          <NAlert
            v-if="step1ParseIssues.length > 0"
            type="error"
            title="配置解析存在以下错误（已保留您填写的内容）"
          >
            <ul class="risk-list">
              <li v-for="(issue, idx) in step1ParseIssues" :key="`step1-iss-${idx}`">
                <span v-if="issue.line" class="mono">[第 {{ issue.line }} 行]</span>
                <span v-if="issue.field" class="mono">[{{ issue.field }}]</span>
                {{ formatImportIssueMessage(issue) }}
              </li>
            </ul>
          </NAlert>

          <div class="import-footer">
            <NButton @click="handleDrawerUpdateShow(false)">取消</NButton>
            <NButton
              type="primary"
              :loading="draft.fileReading || previewLoading"
              :disabled="!canProceedStep1"
              @click="goNextFromStep1"
            >
              下一步：选择目标设备
              <template #icon>
                <NIcon :component="ArrowRight" aria-hidden="true" />
              </template>
            </NButton>
          </div>
        </section>

        <!-- Step 2: 选择设备与对接目标 -->
        <section v-else-if="draft.step === 2" class="import-step-section">
          <ErrorAlert v-if="nodesError" :error="nodesError" retryable @retry="loadPanelResources" />
          <ErrorAlert v-if="frpsError" :error="frpsError" retryable @retry="loadPanelResources" />
          <NAlert v-if="nodesIncompleteMessage" type="warning" title="设备列表未完整加载">
            <p class="confirm-alert-text">{{ nodesIncompleteMessage }}</p>
            <NButton size="small" secondary @click="loadPanelResources">重试加载设备</NButton>
          </NAlert>
          <ErrorAlert :error="previewError" retryable @retry="() => void schedulePreview(true)" />

          <NAlert v-if="previewData?.kind" type="info">
            已识别为
            <strong>{{ previewData.kind }}</strong>
            <template v-if="previewData.format">
              （格式：<span class="mono">{{ previewData.format.toUpperCase() }}</span>）
            </template>
            <template v-if="previewData.instance?.source_server?.host">
              · 原配置服务端：
              <span class="mono">
                {{ previewData.instance.source_server.host }}:{{ previewData.instance.source_server.port ?? '' }}
              </span>
            </template>
            。{{ previewPending || previewLoading ? '正在同步预览…' : '每次调整以下选项都会自动合并请求并刷新预览结果。' }}
          </NAlert>

          <NAlert v-else-if="previewPending || previewLoading" type="info">
            正在解析配置并加载预览…
          </NAlert>

          <NAlert v-else-if="previewData && !previewData.kind" type="warning">
            未能识别配置类型，请核对配置原文或手动指定类型与格式后刷新预览。
          </NAlert>

          <NSpin :show="resourcesLoading">
            <NForm label-placement="top" class="import-target-form">
              <NFormItem label="配置类型 / 格式覆盖" path="kind">
                <div class="import-mode-grid">
                  <NSelect
                    :value="draft.kind"
                    :options="KIND_OPTIONS"
                    aria-label="配置类型"
                    @update:value="onStep2KindChange"
                  />
                  <NSelect
                    :value="draft.format"
                    :options="FORMAT_OPTIONS"
                    aria-label="配置格式"
                    @update:value="onStep2FormatChange"
                  />
                </div>
              </NFormItem>

              <NFormItem
                label="目标设备（Node）"
                path="nodeId"
                :label-props="{ for: 'import-node-select' }"
              >
                <NSelect
                  :value="draft.nodeId"
                  filterable
                  clearable
                  :options="nodeOptions"
                  placeholder="请选择要运行该实例的设备"
                  :input-props="{ id: 'import-node-select' }"
                  @update:value="onNodeChange"
                />
              </NFormItem>

              <template v-if="resolvedKind === 'frps'">
                <NFormItem
                  label="对外访问地址（public_host）"
                  path="publicHost"
                  :label-props="{ for: 'import-public-host' }"
                  feedback="导入 frps 必填，配置原文不提供此信息，供所有 frpc 与隧道访问地址使用"
                >
                  <NInput
                    :value="draft.publicHost"
                    placeholder="例如 frp.example.com 或 203.0.113.10"
                    :input-props="{ id: 'import-public-host' }"
                    @update:value="onPublicHostChange"
                  />
                </NFormItem>

                <NFormItem
                  label="主监听端口覆盖（可选）"
                  path="bindPort"
                  :label-props="{ for: 'import-bind-port' }"
                  feedback="留空则沿用原配置中的 bind_port"
                >
                  <NInputNumber
                    :value="draft.bindPort"
                    :min="1"
                    :max="65535"
                    :precision="0"
                    clearable
                    style="width: 100%"
                    placeholder="留空沿用配置端口"
                    :input-props="{ id: 'import-bind-port' }"
                    @update:value="onBindPortChange"
                  />
                </NFormItem>
              </template>

              <NFormItem
                v-else
                label="对接面板中的 frps 服务端（优先推荐匹配项）"
                path="frpsId"
                :label-props="{ for: 'import-frps-select' }"
                :feedback="
                  frpsError
                    ? 'frps 列表加载失败，已清空旧选项，请重试后再选择'
                    : frpsList.length === 0 && (previewData?.frps_candidates?.length ?? 0) === 0
                      ? '当前面板尚无可选 frps，请先在“服务端”页面创建或导入 frps'
                      : '优先选择带有【推荐】或【候选匹配】标识的 frps 实例'
                "
              >
                <NSelect
                  :value="getEffectiveFrpsId(draft)"
                  filterable
                  clearable
                  :options="frpsOptions"
                  placeholder="请选择要接入的面板 frps 实例"
                  :input-props="{ id: 'import-frps-select' }"
                  @update:value="onFrpsChange"
                />
              </NFormItem>

              <NFormItem
                label="实例名称（可选）"
                path="instanceName"
                :label-props="{ for: 'import-instance-name' }"
              >
                <NInput
                  :value="draft.instanceName"
                  placeholder="留空则使用配置或系统默认名称"
                  :input-props="{ id: 'import-instance-name' }"
                  @update:value="onInstanceNameChange"
                />
              </NFormItem>
            </NForm>
          </NSpin>

          <div class="import-footer">
            <NButton @click="draft.step = 1">
              <template #icon>
                <NIcon :component="ArrowLeft" aria-hidden="true" />
              </template>
              上一步
            </NButton>
            <NSpace wrap>
              <NButton secondary :loading="previewLoading" @click="schedulePreview(true)">
                <template #icon>
                  <NIcon :component="RefreshCw" aria-hidden="true" />
                </template>
                立即刷新预览
              </NButton>
              <NButton type="primary" :disabled="!canProceedStep2" @click="goNextFromStep2">
                下一步：查看预览明细
                <template #icon>
                  <NIcon :component="ArrowRight" aria-hidden="true" />
                </template>
              </NButton>
            </NSpace>
          </div>
        </section>

        <!-- Step 3: 预览明细、勾选改名改端口与问题分组 -->
        <section v-else-if="draft.step === 3" class="import-step-section">
          <ErrorAlert :error="previewError" retryable @retry="schedulePreview(true)" />

          <NSpin :show="previewLoading">
            <div v-if="previewData" class="preview-stack">
              <!-- 问题分组（必须处理、冲突、不支持、会忽略、提醒） -->
              <NCard size="small" title="配置诊断与问题分组">
                <NSpace :size="6" wrap class="issue-summary-tags">
                  <NTag
                    v-for="key in ISSUE_GROUP_ORDER"
                    :key="key"
                    size="small"
                    :type="ISSUE_GROUP_META[key].tagType"
                    :bordered="groupedIssues[key].length > 0"
                  >
                    {{ ISSUE_GROUP_META[key].label }}：{{ groupedIssues[key].length }}
                  </NTag>
                </NSpace>

                <NEmpty
                  v-if="ISSUE_GROUP_ORDER.every((k: ImportIssueGroupKey) => groupedIssues[k].length === 0)"
                  description="未发现配置问题，所有解析字段均符合预期。"
                />

                <div v-else class="issue-groups-list">
                  <template v-for="groupKey in ISSUE_GROUP_ORDER" :key="groupKey">
                    <div
                      v-if="groupedIssues[groupKey].length > 0"
                      class="issue-group-block"
                    >
                      <div class="issue-group-head">
                        <NTag size="small" :type="ISSUE_GROUP_META[groupKey].tagType" bordered>
                          {{ ISSUE_GROUP_META[groupKey].label }}（{{ groupedIssues[groupKey].length }}）
                        </NTag>
                        <span class="issue-group-desc">
                          {{ ISSUE_GROUP_META[groupKey].description }}
                        </span>
                      </div>
                      <ul class="issue-items">
                        <li
                          v-for="issue in groupedIssues[groupKey]"
                          :key="issue.id"
                          class="issue-row"
                        >
                          <div class="issue-row-main">
                            <span class="issue-msg">{{ issue.message }}</span>
                            <span v-if="issue.line" class="mono issue-badge">
                              第 {{ issue.line }} 行
                            </span>
                            <span v-if="issue.index !== null" class="mono issue-badge">
                              {{ findEntryTitleByIndex(issue.index) }}
                            </span>
                            <span v-if="issue.field" class="mono issue-badge">
                              {{ issue.field }}
                            </span>
                          </div>
                          <NButton
                            v-if="issue.line || issue.index !== null || issue.field"
                            size="tiny"
                            secondary
                            @click="locateIssue(issue)"
                          >
                            <template #icon>
                              <NIcon :component="Crosshair" aria-hidden="true" />
                            </template>
                            定位
                          </NButton>
                        </li>
                      </ul>
                    </div>
                  </template>
                </div>

                <!-- 仅展示行号与字段名，绝不展示配置原文片段 -->
                <NAlert
                  v-if="highlightedLine || highlightedField || highlightedEntryIndex !== null"
                  id="import-locate-banner"
                  type="info"
                  closable
                  class="locate-banner"
                  @close="() => { highlightedLine = null; highlightedField = ''; highlightedEntryIndex = null }"
                >
                  已定位：
                  <span v-if="highlightedLine" class="mono">第 {{ highlightedLine }} 行</span>
                  <span v-if="highlightedField" class="mono">
                    {{ highlightedLine ? ' · ' : '' }}字段 {{ highlightedField }}
                  </span>
                  <span v-if="highlightedEntryIndex !== null" class="mono">
                    {{ highlightedLine || highlightedField ? ' · ' : '' }}{{ findEntryTitleByIndex(highlightedEntryIndex) }}
                  </span>
                </NAlert>
              </NCard>

              <!-- 可导入实例字段（敏感字段仅显示“已填写”） -->
              <NCard size="small" title="可导入实例字段摘要">
                <NDescriptions
                  bordered
                  :column="isMobile ? 1 : 2"
                  size="small"
                  label-placement="left"
                >
                  <NDescriptionsItem
                    v-for="field in instanceFieldRows"
                    :key="field.key"
                    :label="field.label"
                  >
                    <span class="mono">{{ field.displayValue }}</span>
                  </NDescriptionsItem>
                </NDescriptions>
              </NCard>

              <!-- 逐条勾选隧道（含可改名称与端口） -->
              <NCard
                v-if="proxyEntries.length > 0"
                size="small"
                :title="`隧道列表（可导入 ${importableProxyCount} / 共 ${proxyEntries.length}）`"
              >
                <div class="entry-list">
                  <div
                    v-for="entry in proxyEntries"
                    :id="`import-entry-${entry.index}`"
                    :key="entry.index"
                    :class="[
                      'entry-card',
                      { 'entry-card-highlighted': highlightedEntryIndex === entry.index },
                    ]"
                  >
                    <div class="entry-card-top">
                      <NCheckbox
                        :checked="getEffectiveEntryState(entry).selected"
                        :disabled="!entry.importable"
                        @update:checked="(checked: boolean) => updateEntryEdit(entry, { selected: checked })"
                      >
                        <strong class="mono">
                          {{ formatNonSecretValue(entry.fields?.name) }}
                        </strong>
                      </NCheckbox>
                      <NSpace :size="6" wrap>
                        <NTag size="small" bordered>
                          {{ String(entry.fields?.type || 'proxy').toUpperCase() }}
                        </NTag>
                        <NTag v-if="entry.secrets_set?.length" size="small" type="info" bordered>
                          敏感字段已填写（{{ entry.secrets_set.join('、') }}）
                        </NTag>
                        <NTag v-if="!entry.importable" size="small" type="warning" bordered>
                          不可导入
                        </NTag>
                      </NSpace>
                    </div>

                    <div class="entry-submeta mono">
                      <span v-if="entry.fields?.local_port">
                        本地：{{ entry.fields?.local_ip || '127.0.0.1' }}:{{ entry.fields.local_port }}
                      </span>
                      <span v-if="entry.fields?.subdomain">子域：{{ entry.fields.subdomain }}</span>
                      <span v-if="Array.isArray(entry.fields?.custom_domains) && entry.fields.custom_domains.length">
                        域名：{{ entry.fields.custom_domains.join(', ') }}
                      </span>
                    </div>

                    <div class="entry-edit-grid">
                      <div class="import-field">
                        <label :for="`tunnel-name-${entry.index}`" class="import-field-label">
                          隧道名称
                        </label>
                        <NInput
                          :value="getEffectiveEntryState(entry).name"
                          size="small"
                          :disabled="!getEffectiveEntryState(entry).selected"
                          :status="entryEditErrors[entry.index]?.nameError ? 'error' : undefined"
                          :input-props="{ id: `tunnel-name-${entry.index}` }"
                          @update:value="(v: string) => updateEntryEdit(entry, { name: v })"
                        />
                        <span v-if="entryEditErrors[entry.index]?.nameError" class="entry-field-error">
                          {{ entryEditErrors[entry.index]?.nameError }}
                        </span>
                      </div>
                      <div v-if="isPortEditableEntry(entry)" class="import-field">
                        <label :for="`tunnel-port-${entry.index}`" class="import-field-label">
                          远程端口（留空或填 0 自动分配）
                        </label>
                        <NInputNumber
                          :value="getEffectiveEntryState(entry).port"
                          size="small"
                          :min="0"
                          :max="65535"
                          :precision="0"
                          clearable
                          placeholder="留空自动分配"
                          style="width: 100%"
                          :disabled="!getEffectiveEntryState(entry).selected"
                          :input-props="{ id: `tunnel-port-${entry.index}` }"
                          @update:value="(v: number | null) => updateEntryEdit(entry, { port: v })"
                        />
                      </div>
                    </div>
                  </div>
                </div>
              </NCard>

              <!-- 逐条勾选访问端 -->
              <NCard
                v-if="visitorEntries.length > 0"
                size="small"
                :title="`访问端列表（可导入 ${importableVisitorCount} / 共 ${visitorEntries.length}）`"
              >
                <div class="entry-list">
                  <div
                    v-for="entry in visitorEntries"
                    :id="`import-entry-${entry.index}`"
                    :key="entry.index"
                    :class="[
                      'entry-card',
                      { 'entry-card-highlighted': highlightedEntryIndex === entry.index },
                    ]"
                  >
                    <div class="entry-card-top">
                      <NCheckbox
                        :checked="getEffectiveEntryState(entry).selected"
                        :disabled="!entry.importable"
                        @update:checked="(checked: boolean) => updateEntryEdit(entry, { selected: checked })"
                      >
                        <strong class="mono">
                          {{ formatNonSecretValue(entry.fields?.name) }}
                        </strong>
                      </NCheckbox>
                      <NSpace :size="6" wrap>
                        <NTag size="small" type="info" bordered>
                          {{ (entry.target_type || 'stcp').toUpperCase() }}
                        </NTag>
                        <NTag v-if="entry.target_name" size="small" bordered>
                          目标：{{ entry.target_name }}
                        </NTag>
                        <NTag v-if="entry.secrets_set?.length" size="small" type="info" bordered>
                          敏感字段已填写
                        </NTag>
                        <NTag v-if="!entry.importable" size="small" type="warning" bordered>
                          不可导入
                        </NTag>
                      </NSpace>
                    </div>

                    <div class="entry-edit-grid">
                      <div class="import-field">
                        <label :for="`visitor-name-${entry.index}`" class="import-field-label">
                          访问端名称
                        </label>
                        <NInput
                          :value="getEffectiveEntryState(entry).name"
                          size="small"
                          :disabled="!getEffectiveEntryState(entry).selected"
                          :status="entryEditErrors[entry.index]?.nameError ? 'error' : undefined"
                          :input-props="{ id: `visitor-name-${entry.index}` }"
                          @update:value="(v: string) => updateEntryEdit(entry, { name: v })"
                        />
                        <span v-if="entryEditErrors[entry.index]?.nameError" class="entry-field-error">
                          {{ entryEditErrors[entry.index]?.nameError }}
                        </span>
                      </div>
                      <div class="import-field">
                        <label :for="`visitor-port-${entry.index}`" class="import-field-label">
                          本地绑定端口
                        </label>
                        <NInputNumber
                          :value="getEffectiveEntryState(entry).port"
                          size="small"
                          :min="1"
                          :max="65535"
                          :precision="0"
                          clearable
                          placeholder="须填 1–65535"
                          style="width: 100%"
                          :disabled="!getEffectiveEntryState(entry).selected"
                          :status="entryEditErrors[entry.index]?.portError ? 'error' : undefined"
                          :input-props="{ id: `visitor-port-${entry.index}` }"
                          @update:value="(v: number | null) => updateEntryEdit(entry, { port: v })"
                        />
                        <span v-if="entryEditErrors[entry.index]?.portError" class="entry-field-error">
                          {{ entryEditErrors[entry.index]?.portError }}
                        </span>
                      </div>
                    </div>
                  </div>
                </div>
              </NCard>
            </div>
          </NSpin>

          <NAlert
            v-if="previewData && !canProceedStep3 && !previewLoading && !previewPending && !previewError"
            type="error"
          >
            {{
              hasEntryEditErrors
                ? '部分已勾选条目的名称或必填端口为空，请补充填写或取消勾选后再继续。'
                : blockingIssueCount > 0
                  ? `存在 ${blockingIssueCount} 项“必须处理”或“冲突”问题，请调整对应配置或取消勾选冲突条目后再继续。`
                  : '当前预览条件未就绪，请核对目标设置或诊断提醒。'
            }}
          </NAlert>

          <div class="import-footer">
            <NButton @click="draft.step = 2">
              <template #icon>
                <NIcon :component="ArrowLeft" aria-hidden="true" />
              </template>
              上一步
            </NButton>
            <NButton type="primary" :disabled="!canProceedStep3" @click="goNextFromStep3">
              下一步：确认导入
              <template #icon>
                <NIcon :component="ArrowRight" aria-hidden="true" />
              </template>
            </NButton>
          </div>
        </section>

        <!-- Step 4: 风险确认与提交 -->
        <section v-else-if="draft.step === 4" class="import-step-section">
          <NAlert type="warning" title="导入前必须确认的运行与凭证说明">
            <template #icon>
              <NIcon :component="ShieldAlert" aria-hidden="true" />
            </template>
            <ul class="risk-list">
              <li>
                <strong>导入后新实例为停止状态：</strong>
                为避免与设备上正在运行的旧进程争抢端口，导入后不会自动启动。请<strong>先停掉设备上原有的 frp 进程</strong>，再在面板手动启动新实例，否则会抢端口失败。
              </li>
              <li v-if="hasTokenReplaced">
                <strong>将生成新 token：</strong>
                原配置未提供符合面板要求的长度凭证，导入时将由面板生成新 <span class="mono">auth_token</span>；同一服务端下的<strong>其他所有 <span class="mono">frpc</span> 实例均须同步更新此新 token</strong> 才能连接。
              </li>
              <li v-if="hasTokenChanged">
                <strong>将改用面板保存的 token：</strong>
                原配置中的 token 与所选面板 <span class="mono">frps</span> 不同，导入后该 <span class="mono">frpc</span> 将改用面板保存的 token 与服务端通信。
              </li>
            </ul>
          </NAlert>

          <NAlert
            v-if="currentSkippedSummary.unimportedCount > 0 || currentSkippedSummary.unimportedFields.length > 0"
            type="info"
            title="本次不会导入的条目与字段说明"
          >
            <ul class="risk-list">
              <li>
                共有 <strong>{{ currentSkippedSummary.unimportedCount }}</strong> 条配置条目（不可导入或未勾选）不会写入面板。
              </li>
              <li v-if="currentSkippedSummary.unimportedFields.length > 0">
                以下不支持或由面板接管的字段不会导入：
                <span class="mono">{{ currentSkippedSummary.unimportedFields.join('；') }}</span>
              </li>
            </ul>
          </NAlert>

          <!-- 结果不明：锁定提交，只提供去列表核对与用户明确确认“已核对，没有创建”后的重新开始入口 -->
          <NAlert
            v-if="confirmUncertainLocked"
            type="warning"
            title="导入结果待确认（请先到列表核对，不要直接重试）"
          >
            <template #icon>
              <NIcon :component="HelpCircle" aria-hidden="true" />
            </template>
            <p class="confirm-alert-text">{{ confirmUncertainMessage }}</p>
            <NSpace wrap>
              <NButton size="small" type="primary" @click="requestUncertainListNav('frps')">
                前往服务端列表核对
              </NButton>
              <NButton size="small" secondary @click="requestUncertainListNav('devices')">
                前往设备列表核对
              </NButton>
              <NButton size="small" secondary @click="requestUncertainListNav('tunnels')">
                前往隧道列表核对
              </NButton>
              <NButton size="small" warning secondary @click="restartConfirmOpen = true">
                已核对，没有创建
              </NButton>
            </NSpace>
          </NAlert>

          <!-- 明确失败：保留全部输入，错误/冲突与提醒分开展示 -->
          <template v-if="confirmRejectedError">
            <ErrorAlert :error="confirmRejectedError" title="导入未完成（已保留全部配置与勾选状态）" />
            <NAlert
              v-if="confirmBlockingIssues.length > 0 || confirmRejectedFields.length > 0"
              type="error"
              title="逐条失败原因"
            >
              <ul class="risk-list">
                <li v-for="(issue, idx) in confirmBlockingIssues" :key="`iss-${idx}`">
                  <span v-if="issue.index !== undefined" class="mono">
                    [{{ findEntryTitleByIndex(issue.index) }}]
                  </span>
                  <span v-if="issue.line" class="mono">（第 {{ issue.line }} 行）</span>
                  {{ formatImportIssueMessage(issue) }}
                </li>
                <li v-for="(item, idx) in confirmRejectedFields" :key="`fld-${idx}`">
                  <span class="mono">{{ item.field || '通用' }}</span>：{{ item.message }}
                </li>
              </ul>
            </NAlert>
            <NAlert
              v-if="confirmNoticeIssues.length > 0"
              type="info"
              title="附加提醒与忽略项"
            >
              <ul class="risk-list">
                <li v-for="(issue, idx) in confirmNoticeIssues" :key="`note-${idx}`">
                  <span v-if="issue.index !== undefined" class="mono">
                    [{{ findEntryTitleByIndex(issue.index) }}]
                  </span>
                  {{ formatImportIssueMessage(issue) }}
                </li>
              </ul>
            </NAlert>
          </template>

          <NCheckbox v-model:checked="draft.acknowledgedRisk" :disabled="confirmUncertainLocked">
            我已确认：导入后实例为停止状态，需先停掉设备上原有 frp 进程再于面板启动
          </NCheckbox>

          <div class="import-footer">
            <NButton :disabled="confirming" @click="draft.step = 3">
              <template #icon>
                <NIcon :component="ArrowLeft" aria-hidden="true" />
              </template>
              返回预览调整
            </NButton>
            <NButton
              type="primary"
              :loading="confirming"
              :disabled="!canSubmitConfirm"
              @click="submitConfirm"
            >
              确认并执行导入
            </NButton>
          </div>
        </section>

        <!-- Step 5: 完成并可跳转到实例和隧道 -->
        <section v-else class="import-step-section">
          <NAlert type="success" title="配置导入完成">
            <template #icon>
              <NIcon :component="CheckCircle2" aria-hidden="true" />
            </template>
            <p class="confirm-alert-text">
              实例 <strong class="mono">{{ confirmResult?.instance_id }}</strong>（类型：
              {{ confirmResolvedKind }}）已创建，共导入
              {{ confirmResult?.tunnel_ids.length ?? 0 }} 条隧道、
              {{ confirmResult?.visitor_ids.length ?? 0 }} 个访问端。
            </p>
            <p class="confirm-alert-text">
              当前状态为<strong>已停止（{{ confirmResult?.desired_state }}）</strong>，请先停掉设备上原有 frp 进程后再于面板启动。
            </p>
            <ul
              v-if="
                completedSkippedSummary.unimportedCount > 0 ||
                completedSkippedSummary.unimportedFields.length > 0
              "
              class="risk-list"
            >
              <li>
                未导入条目：{{ completedSkippedSummary.unimportedCount }} 条。
              </li>
              <li v-if="completedSkippedSummary.unimportedFields.length > 0">
                未导入或忽略字段：
                <span class="mono">{{ completedSkippedSummary.unimportedFields.join('；') }}</span>
              </li>
            </ul>
          </NAlert>

          <NSpace wrap class="complete-actions">
            <NButton type="primary" @click="navigateAfterImport('instance')">
              前往{{ confirmResolvedKind === 'frps' ? '服务端' : '设备 frpc' }}实例列表
            </NButton>
            <NButton
              v-if="confirmResolvedKind === 'frpc'"
              secondary
              @click="navigateAfterImport('tunnels')"
            >
              查看对应隧道
            </NButton>
            <NButton
              v-if="(confirmResult?.visitor_ids.length ?? 0) > 0"
              secondary
              @click="navigateAfterImport('visitors')"
            >
              查看对应访问端
            </NButton>
            <NButton quaternary @click="handleDrawerUpdateShow(false)">关闭抽屉</NButton>
          </NSpace>
        </section>
      </div>
    </NDrawerContent>
  </NDrawer>

  <ConfirmDialog
    v-model:show="discardConfirmOpen"
    :title="discardDialogMeta.title"
    :description="discardDialogMeta.description"
    :confirm-text="discardDialogMeta.confirmText"
    :cancel-text="discardDialogMeta.cancelText"
    danger
    @confirm="confirmDiscardAndClose"
  >
    <template #default>
      <NAlert type="warning">
        <template #icon>
          <NIcon :component="AlertTriangle" aria-hidden="true" />
        </template>
        未提交的敏感内容不会保存到浏览器本地存储。
      </NAlert>
    </template>
  </ConfirmDialog>

  <ConfirmDialog
    :show="uncertainNavTarget !== null"
    title="结果待确认：离开前请确认是否保留当前输入"
    description="当前抽屉内仍保留着您填写的配置原文和调整内容；直接在本页跳转将会清空这些输入（若服务实际未导入需要重新填写）。"
    confirm-text="清空输入并跳转"
    cancel-text="保留输入并留在当前页"
    danger
    @update:show="(v) => !v && (uncertainNavTarget = null)"
    @confirm="confirmClearAndNavigateUncertain"
  >
    <template #default>
      <NSpace vertical :size="8">
        <NAlert type="warning">
          推荐在新标签页打开列表核对，这样不会丢失当前已填写的原文和修改。
        </NAlert>
        <NButton size="small" secondary @click="openUncertainTargetInNewTab">
          新标签页打开列表核对（保留当前输入）
        </NButton>
      </NSpace>
    </template>
  </ConfirmDialog>

  <ConfirmDialog
    v-model:show="restartConfirmOpen"
    title="确认已核对且面板未创建本次实例？"
    description="只有在前往面板列表核对并确认没有生成本次实例后，才可解锁并重新开始导入；否则可能造成重复创建或冲突。"
    confirm-text="已核对没有创建，重新开始"
    cancel-text="继续核对"
    @confirm="confirmRestartAfterUncertainVerification"
  />
</template>

<style scoped>
.import-drawer-body {
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-width: 0;
}

.import-drawer-body :deep(.n-card-header) {
  flex-wrap: wrap;
  gap: 6px;
}

.issue-summary-tags {
  margin-bottom: 10px;
}

.import-steps {
  padding-bottom: 12px;
  border-bottom: 1px solid var(--zfrp-border);
}

.import-step-section {
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-width: 0;
}

.import-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.import-file-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 10px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background: var(--zfrp-surface-muted);
  font-size: 12px;
  max-width: 100%;
  overflow-wrap: anywhere;
}

.import-mode-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
  width: 100%;
}

.import-field {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}

.import-field-label {
  font-size: 13px;
  font-weight: 500;
  color: var(--zfrp-text);
}

.entry-field-error {
  font-size: 12px;
  color: var(--zfrp-danger);
}

.preview-stack {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.issue-groups-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.issue-group-block {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding-bottom: 8px;
  border-bottom: 1px dashed var(--zfrp-border);
}

.issue-group-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.issue-group-desc {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.issue-items {
  margin: 0;
  padding-left: 16px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.issue-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 13px;
}

.issue-row-main {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  min-width: 0;
}

.issue-msg {
  overflow-wrap: anywhere;
}

.issue-badge {
  font-size: 12px;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--zfrp-surface-muted);
  border: 1px solid var(--zfrp-border);
}

.locate-banner {
  margin-top: 10px;
}

.entry-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.entry-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 10px;
  border-radius: 8px;
  border: 1px solid var(--zfrp-border);
  background: var(--zfrp-surface-muted);
}

.entry-card-highlighted {
  outline: 2px solid var(--zfrp-accent);
  outline-offset: 1px;
}

.entry-card-top {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.entry-submeta {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 12px;
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.entry-edit-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}

.risk-list {
  margin: 0;
  padding-left: 18px;
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 13px;
  line-height: 1.55;
}

.confirm-alert-text {
  margin: 0 0 8px;
  overflow-wrap: anywhere;
}

.import-footer {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 10px;
  padding-top: 10px;
  border-top: 1px solid var(--zfrp-border);
}

@media (max-width: 767px) {
  .import-mode-grid,
  .entry-edit-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .import-footer :deep(.n-button),
  .complete-actions :deep(.n-button) {
    flex: 1 1 auto;
    max-width: 100%;
    height: auto;
    min-height: 44px;
  }

  .import-footer :deep(.n-button__content),
  .complete-actions :deep(.n-button__content) {
    white-space: normal;
    text-align: center;
  }
}
</style>
