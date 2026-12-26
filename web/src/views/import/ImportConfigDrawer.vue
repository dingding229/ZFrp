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
  buildConfigImportRequest,
  buildPreviewFieldRows,
  classifyImportConfirmError,
  countBlockingIssues,
  createEmptyImportDraft,
  createPreviewCoordinator,
  formatNonSecretValue,
  groupImportIssues,
  hasUncommittedImportState,
  ISSUE_GROUP_META,
  ISSUE_GROUP_ORDER,
  maskSensitiveConfigLine,
  MAX_IMPORT_BYTES,
  validateImportConfigText,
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
const fileInputRef = ref<HTMLInputElement | null>(null)
const fileReadError = ref('')

// 设备与 frps 选项
const resourcesLoading = ref(false)
const resourcesError = ref<unknown>(null)
const nodes = ref<ImportNodeItem[]>([])
const frpsList = ref<ImportFrpsItem[]>([])

// 预览状态
const previewLoading = ref(false)
const previewError = ref<unknown>(null)
const previewRejectedIssues = ref<ConfigImportIssue[]>([])
const previewData = ref<ConfigImportPreview | null>(null)

// 定位状态
const highlightedLine = ref<number | null>(null)
const highlightedEntryIndex = ref<number | null>(null)

// 确认提交状态
const confirming = ref(false)
const confirmResult = ref<ConfigImportCreated | null>(null)
const confirmResolvedKind = ref<'frps' | 'frpc'>('frpc')
const confirmRejectedError = ref<unknown>(null)
const confirmRejectedIssues = ref<ConfigImportIssue[]>([])
const confirmRejectedFields = ref<Array<{ field: string; message: string }>>([])
const confirmUncertainMessage = ref('')

// 关闭确认对话框
const discardConfirmOpen = ref(false)

const previewCoordinator = createPreviewCoordinator<ConfigImportRequest, ConfigImportPreview>({
  delayMs: 250,
  execute: (req, signal) => previewConfigImport(req, signal),
  onStart: () => {
    previewLoading.value = true
    previewError.value = null
    previewRejectedIssues.value = []
  },
  onSuccess: (res) => {
    previewRejectedIssues.value = []
    previewData.value = res
    if (res.kind === 'frps' && !draft.publicHost) {
      const parsedHost = res.instance?.fields?.public_host
      if (typeof parsedHost === 'string' && parsedHost) {
        draft.publicHost = parsedHost
      }
    }
    if (res.kind === 'frpc' && !draft.frpsId && res.suggested_frps_id) {
      draft.frpsId = res.suggested_frps_id
    }
  },
  onError: (err) => {
    previewError.value = err
    if (err instanceof ConfigImportRejectedError) {
      previewRejectedIssues.value = err.issues
    }
    const is422 =
      (err instanceof ConfigImportRejectedError || err instanceof ApiError) &&
      err.status === 422
    if (is422) {
      // 预览 422（例如 TOML 结构超限）：保留全部已填内容并回到内容输入处展示原因
      previewData.value = null
      draft.step = 1
    }
  },
  onSettled: () => {
    previewLoading.value = false
  },
})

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

const instanceFieldRows = computed(() =>
  buildPreviewFieldRows(previewData.value?.instance?.fields, previewData.value?.secrets_set),
)

const proxyEntries = computed(() =>
  (previewData.value?.tunnels ?? []).filter((item) => item.kind === 'proxy'),
)
const visitorEntries = computed(() =>
  (previewData.value?.tunnels ?? []).filter((item) => item.kind === 'visitor'),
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
  const suggestedId = previewData.value?.suggested_frps_id ?? null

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
  if (entry.kind === 'visitor') return true
  const t = String(entry.fields?.type || '').toLowerCase()
  return t === 'tcp' || t === 'udp'
}

function getEffectiveEntryState(entry: ConfigImportTunnelItem): {
  selected: boolean
  name: string
  port: number | null
} {
  const edit = draft.itemEdits[entry.index]
  const rawName = typeof entry.fields?.name === 'string' ? entry.fields.name : `item-${entry.index}`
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
    name: edit?.name ?? rawName,
    port: edit?.port !== undefined ? edit.port : defaultPort,
  }
}

function schedulePreview(immediate = false) {
  if (!textValidation.value.ok) return
  const req = buildConfigImportRequest(draft, previewData.value)
  void previewCoordinator.schedule(req, { immediate })
}

async function loadPanelResources() {
  resourcesLoading.value = true
  resourcesError.value = null
  try {
    const [loadedNodes, loadedFrps] = await Promise.all([listImportNodes(), listImportFrps()])
    nodes.value = loadedNodes
    frpsList.value = loadedFrps
  } catch (err) {
    resourcesError.value = err
  } finally {
    resourcesLoading.value = false
  }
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
  if (file.size > MAX_IMPORT_BYTES) {
    fileReadError.value = `文件大小 ${(file.size / 1024).toFixed(1)} KiB 超过 1 MiB 上限`
    return
  }
  try {
    const text = await file.text()
    const check = validateImportConfigText(text, file.size)
    if (!check.ok) {
      fileReadError.value = check.error
      return
    }
    draft.fileName = file.name
    draft.fileSizeBytes = file.size
    draft.rawText = text
    previewError.value = null
    previewRejectedIssues.value = []
    previewData.value = null
    draft.itemEdits = {}
  } catch {
    fileReadError.value = '读取文件文本失败，请确认文件为 UTF-8 纯文本配置'
  }
}

function handleTextChange(val: string) {
  fileReadError.value = ''
  previewError.value = null
  previewRejectedIssues.value = []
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
  previewData.value = null
  previewError.value = null
  previewRejectedIssues.value = []
  draft.itemEdits = {}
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
      name: patch.name ?? current.name,
      port: patch.port !== undefined ? patch.port : current.port,
    },
  }
  schedulePreview(false)
}

function onFormatChange(val: string) {
  draft.format = val as ConfigImportFormat
}

function onKindChange(val: string) {
  draft.kind = val as ConfigImportKind
}

function onStep2FormatChange(val: string) {
  draft.format = val as ConfigImportFormat
  schedulePreview(false)
}

function onStep2KindChange(val: string) {
  draft.kind = val as ConfigImportKind
  schedulePreview(false)
}

function onNodeChange(val: string | null) {
  draft.nodeId = val
  schedulePreview(false)
}

function onFrpsChange(val: string | null) {
  draft.frpsId = val
  schedulePreview(false)
}

function onPublicHostChange(val: string) {
  draft.publicHost = val
  schedulePreview(false)
}

function onInstanceNameChange(val: string) {
  draft.instanceName = val
  schedulePreview(false)
}

function onBindPortChange(val: number | null) {
  draft.bindPort = val
  schedulePreview(false)
}

const maskedConfigLines = computed(() => {
  if (!draft.rawText) return []
  return draft.rawText.split(/\r?\n/).map((line, idx) => ({
    num: idx + 1,
    text: maskSensitiveConfigLine(line),
  }))
})

const lineSnippetRange = computed(() => {
  if (!highlightedLine.value) return []
  const start = Math.max(1, highlightedLine.value - 2)
  const end = Math.min(maskedConfigLines.value.length, highlightedLine.value + 2)
  return maskedConfigLines.value.slice(start - 1, end)
})

function findEntryTitleByIndex(index: number): string {
  const entry = previewData.value?.tunnels.find((t) => t.index === index)
  if (!entry) return `条目 #${index + 1}`
  const name = typeof entry.fields?.name === 'string' && entry.fields.name ? entry.fields.name : `#${index + 1}`
  return `${entry.kind === 'visitor' ? '访问端' : '隧道'} ${name}`
}

async function locateIssue(issue: NormalizedImportIssue) {
  highlightedLine.value = issue.line
  highlightedEntryIndex.value = issue.index
  await nextTick()
  if (issue.index !== null) {
    const el = document.getElementById(`import-entry-${issue.index}`)
    el?.scrollIntoView({ behavior: 'smooth', block: 'center' })
  } else if (issue.line) {
    const lineEl = document.getElementById('import-line-viewer')
    lineEl?.scrollIntoView({ behavior: 'smooth', block: 'center' })
  }
}

const step2Valid = computed(() => {
  if (!draft.nodeId) return false
  if (resolvedKind.value === 'frps' && !draft.publicHost.trim()) return false
  if (
    resolvedKind.value === 'frpc' &&
    !draft.frpsId &&
    !previewData.value?.suggested_frps_id
  ) {
    return false
  }
  return true
})

const canProceedStep3 = computed(() => {
  if (!previewData.value || previewLoading.value) return false
  if (!step2Valid.value) return false
  if (blockingIssueCount.value > 0) return false
  return previewData.value.can_confirm
})

function goNextFromStep1() {
  if (!textValidation.value.ok) {
    fileReadError.value = textValidation.value.error
    return
  }
  draft.step = 2
  if (nodes.value.length === 0 && frpsList.value.length === 0) {
    void loadPanelResources()
  }
  schedulePreview(true)
}

function goNextFromStep2() {
  if (!step2Valid.value) return
  draft.step = 3
  if (!previewData.value && !previewLoading.value) {
    schedulePreview(true)
  }
}

function goNextFromStep3() {
  if (!canProceedStep3.value) return
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []
  confirmUncertainMessage.value = ''
  draft.step = 4
}

async function submitConfirm() {
  if (!draft.acknowledgedRisk || confirming.value || !draft.nodeId) return
  confirming.value = true
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []
  confirmUncertainMessage.value = ''

  const req = buildConfigImportRequest(draft, previewData.value, { requireTunnelsArray: true })
  const payload = {
    ...req,
    node_id: draft.nodeId,
  }
  const kindBeforeReset = resolvedKind.value

  try {
    const result = await confirmConfigImport(payload)
    confirmResult.value = result
    confirmResolvedKind.value = kindBeforeReset
    // 导入完成后立即清空配置原文与口令状态
    draft.rawText = ''
    draft.fileName = ''
    draft.fileSizeBytes = 0
    draft.acknowledgedRisk = false
    draft.step = 5
    emit('imported', result)
  } catch (err) {
    const classified = classifyImportConfirmError(err)
    if (classified.kind === 'uncertain') {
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

function clearSecrets() {
  previewCoordinator.reset()
  Object.assign(draft, createEmptyImportDraft(props.defaultEntry))
  fileReadError.value = ''
  previewLoading.value = false
  previewError.value = null
  previewRejectedIssues.value = []
  previewData.value = null
  highlightedLine.value = null
  highlightedEntryIndex.value = null
  confirming.value = false
  confirmResult.value = null
  confirmRejectedError.value = null
  confirmRejectedIssues.value = []
  confirmRejectedFields.value = []
  confirmUncertainMessage.value = ''
  discardConfirmOpen.value = false
}

function hasUncommitted(): boolean {
  return props.show && hasUncommittedImportState(draft)
}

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
  (open) => {
    if (open) {
      draft.entry = props.defaultEntry
      if (nodes.value.length === 0 && frpsList.value.length === 0) {
        void loadPanelResources()
      }
    }
  },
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

onUnmounted(() => {
  window.removeEventListener('beforeunload', handleBeforeUnload)
  clearSecrets()
})

defineExpose({
  clearSecrets,
  hasUncommitted,
})
</script>

<template>
  <NDrawer
    :show="show"
    :width="isMobile ? '100%' : 'min(900px, calc(100vw - 32px))'"
    :mask-closable="!confirming"
    :close-on-esc="!confirming"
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
                  <NIcon :component="Upload" />
                </template>
                选择配置文件（≤ 1 MiB）
              </NButton>
              <NButton v-if="draft.rawText || draft.fileName" quaternary @click="clearRawInput">
                清空配置文本
              </NButton>
            </NSpace>
            <span v-if="draft.fileName" class="import-file-pill mono">
              <NIcon :component="FileText" :size="14" />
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

          <NAlert v-if="fileReadError" type="error">{{ fileReadError }}</NAlert>

          <ErrorAlert
            v-if="previewError && previewRejectedIssues.length === 0"
            :error="previewError"
            title="配置内容未能通过预扫描"
          />

          <NAlert
            v-if="previewRejectedIssues.length > 0"
            type="error"
            title="配置内容超出限制或存在结构错误（已保留您的输入）"
          >
            <ul class="risk-list">
              <li v-for="(issue, idx) in previewRejectedIssues" :key="`prev-iss-${idx}`">
                <span v-if="issue.line" class="mono">[第 {{ issue.line }} 行]</span>
                {{ issue.message }}
              </li>
            </ul>
          </NAlert>

          <div class="import-footer">
            <NButton @click="handleDrawerUpdateShow(false)">取消</NButton>
            <NButton type="primary" :disabled="!textValidation.ok" @click="goNextFromStep1">
              下一步：选择目标设备
              <template #icon>
                <NIcon :component="ArrowRight" />
              </template>
            </NButton>
          </div>
        </section>

        <!-- Step 2: 选择设备与对接目标 -->
        <section v-else-if="draft.step === 2" class="import-step-section">
          <ErrorAlert :error="resourcesError" retryable @retry="loadPanelResources" />
          <ErrorAlert :error="previewError" />

          <NAlert v-if="previewData?.kind || previewData?.format || previewLoading" type="info">
            <template v-if="previewData?.kind || previewData?.format">
              已识别为
              <strong>{{ previewData.kind ?? resolvedKind }}</strong>
              （格式：<span class="mono">{{ (previewData.format || draft.format).toUpperCase() }}</span>）
              <template v-if="previewData.instance?.source_server?.host">
                · 原配置服务端：
                <span class="mono">
                  {{ previewData.instance.source_server.host }}:{{ previewData.instance.source_server.port ?? '' }}
                </span>
              </template>
              。每次调整以下选项都会自动合并请求并刷新预览结果。
            </template>
            <template v-else>
              正在解析配置并加载预览…
            </template>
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
                  frpsList.length === 0 && (previewData?.frps_candidates?.length ?? 0) === 0
                    ? '当前面板尚无可选 frps，请先在“服务端”页面创建或导入 frps'
                    : '优先选择带有【推荐】或【候选匹配】标识的 frps 实例'
                "
              >
                <NSelect
                  :value="draft.frpsId"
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
                <NIcon :component="ArrowLeft" />
              </template>
              上一步
            </NButton>
            <NSpace wrap>
              <NButton secondary :loading="previewLoading" @click="schedulePreview(true)">
                <template #icon>
                  <NIcon :component="RefreshCw" />
                </template>
                立即刷新预览
              </NButton>
              <NButton type="primary" :disabled="!step2Valid" @click="goNextFromStep2">
                下一步：查看预览明细
                <template #icon>
                  <NIcon :component="ArrowRight" />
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
                            v-if="issue.line || issue.index !== null"
                            size="tiny"
                            secondary
                            @click="locateIssue(issue)"
                          >
                            <template #icon>
                              <NIcon :component="Crosshair" />
                            </template>
                            定位
                          </NButton>
                        </li>
                      </ul>
                    </div>
                  </template>
                </div>

                <!-- 行定位代码片段（已对敏感字段值做脱敏遮蔽） -->
                <div
                  v-if="highlightedLine && lineSnippetRange.length > 0"
                  id="import-line-viewer"
                  class="line-viewer"
                >
                  <div class="line-viewer-head">
                    <span>第 {{ highlightedLine }} 行附近（敏感值已脱敏）</span>
                    <NButton size="tiny" quaternary @click="highlightedLine = null">收起</NButton>
                  </div>
                  <pre class="line-viewer-pre mono"><div
                    v-for="item in lineSnippetRange"
                    :key="item.num"
                    :class="['line-code-row', { 'line-code-active': item.num === highlightedLine }]"
                  ><span class="line-no">{{ item.num }}</span><span>{{ item.text }}</span></div></pre>
                </div>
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
                :title="`可导入隧道（${proxyEntries.length}）`"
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
                          :input-props="{ id: `tunnel-name-${entry.index}` }"
                          @update:value="(v: string) => updateEntryEdit(entry, { name: v })"
                        />
                      </div>
                      <div v-if="isPortEditableEntry(entry)" class="import-field">
                        <label :for="`tunnel-port-${entry.index}`" class="import-field-label">
                          远程端口（0 表示自动分配）
                        </label>
                        <NInputNumber
                          :value="getEffectiveEntryState(entry).port"
                          size="small"
                          :min="0"
                          :max="65535"
                          :precision="0"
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
                :title="`可导入访问端（${visitorEntries.length}）`"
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
                          :input-props="{ id: `visitor-name-${entry.index}` }"
                          @update:value="(v: string) => updateEntryEdit(entry, { name: v })"
                        />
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
                          style="width: 100%"
                          :disabled="!getEffectiveEntryState(entry).selected"
                          :input-props="{ id: `visitor-port-${entry.index}` }"
                          @update:value="(v: number | null) => updateEntryEdit(entry, { port: v })"
                        />
                      </div>
                    </div>
                  </div>
                </div>
              </NCard>
            </div>
          </NSpin>

          <NAlert v-if="previewData && !canProceedStep3 && !previewLoading" type="error">
            {{
              blockingIssueCount > 0
                ? `存在 ${blockingIssueCount} 项“必须处理”或“冲突”问题，请修改对应名称/端口、取消勾选冲突条目或返回调整后再继续。`
                : '当前预览条件未就绪（请核对必填字段或未解决诊断问题）。'
            }}
          </NAlert>

          <div class="import-footer">
            <NButton @click="draft.step = 2">
              <template #icon>
                <NIcon :component="ArrowLeft" />
              </template>
              上一步
            </NButton>
            <NButton type="primary" :disabled="!canProceedStep3" @click="goNextFromStep3">
              下一步：确认导入
              <template #icon>
                <NIcon :component="ArrowRight" />
              </template>
            </NButton>
          </div>
        </section>

        <!-- Step 4: 风险确认与提交 -->
        <section v-else-if="draft.step === 4" class="import-step-section">
          <NAlert type="warning" title="导入前必须确认的运行与凭证说明">
            <template #icon>
              <NIcon :component="ShieldAlert" />
            </template>
            <ul class="risk-list">
              <li>
                <strong>导入后新实例为停止状态：</strong>
                为避免与设备上正在运行的旧进程争抢端口，导入后不会自动启动。请<strong>先停掉设备上原有的 frp 进程</strong>，再在面板手动启动新实例，否则会抢端口失败。
              </li>
              <li v-if="resolvedKind === 'frps' || (previewData?.secrets_set?.length ?? 0) > 0">
                <strong>关于 token 被更换的影响：</strong>
                若导入的 <span class="mono">frps</span> 或操作更换了认证 token，同一服务端下的<strong>其他所有 <span class="mono">frpc</span> 实例都要同步更新 token</strong> 并重新下发，否则旧节点会鉴权失败。
              </li>
            </ul>
          </NAlert>

          <!-- 结果不明：不自动重试，提示先到列表核对 -->
          <NAlert
            v-if="confirmUncertainMessage"
            type="warning"
            title="导入结果待确认（请先到列表核对，不要直接重试）"
          >
            <template #icon>
              <NIcon :component="HelpCircle" />
            </template>
            <p class="confirm-alert-text">{{ confirmUncertainMessage }}</p>
            <NSpace wrap>
              <NButton size="small" type="primary" @click="navigateAfterImport('frps')">
                前往服务端列表核对
              </NButton>
              <NButton size="small" secondary @click="navigateAfterImport('devices')">
                前往设备列表核对
              </NButton>
              <NButton size="small" secondary @click="navigateAfterImport('tunnels')">
                前往隧道列表核对
              </NButton>
            </NSpace>
          </NAlert>

          <!-- 明确失败：保留全部输入并逐条展示原因 -->
          <template v-if="confirmRejectedError">
            <ErrorAlert :error="confirmRejectedError" title="导入未完成（已保留全部配置与勾选状态）" />
            <NAlert
              v-if="confirmRejectedIssues.length > 0 || confirmRejectedFields.length > 0"
              type="error"
              title="逐条失败原因"
            >
              <ul class="risk-list">
                <li v-for="(issue, idx) in confirmRejectedIssues" :key="`iss-${idx}`">
                  <span v-if="issue.index !== undefined" class="mono">
                    [{{ findEntryTitleByIndex(issue.index) }}]
                  </span>
                  <span v-if="issue.line" class="mono">（第 {{ issue.line }} 行）</span>
                  {{ issue.message }}
                </li>
                <li v-for="(item, idx) in confirmRejectedFields" :key="`fld-${idx}`">
                  <span class="mono">{{ item.field || '通用' }}</span>：{{ item.message }}
                </li>
              </ul>
            </NAlert>
          </template>

          <NCheckbox v-model:checked="draft.acknowledgedRisk">
            我已确认：导入后实例为停止状态，需先停掉设备上原有 frp 进程再于面板启动
          </NCheckbox>

          <div class="import-footer">
            <NButton :disabled="confirming" @click="draft.step = 3">
              <template #icon>
                <NIcon :component="ArrowLeft" />
              </template>
              返回预览调整
            </NButton>
            <NButton
              type="primary"
              :loading="confirming"
              :disabled="!draft.acknowledgedRisk || Boolean(confirmUncertainMessage)"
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
              <NIcon :component="CheckCircle2" />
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
    title="确认放弃未提交的配置？"
    description="关闭后将立即清空当前粘贴或读取的配置原文（包含口令与修改记录），确定要离开吗？"
    confirm-text="放弃并清空"
    cancel-text="继续编辑"
    danger
    @confirm="confirmDiscardAndClose"
  >
    <template #default>
      <NAlert type="warning">
        <template #icon>
          <NIcon :component="AlertTriangle" />
        </template>
        未提交的敏感内容不会保存到浏览器本地存储。
      </NAlert>
    </template>
  </ConfirmDialog>
</template>

<style scoped>
.import-drawer-body {
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-width: 0;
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

.line-viewer {
  margin-top: 12px;
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  overflow: hidden;
}

.line-viewer-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 6px 10px;
  font-size: 12px;
  background: var(--zfrp-surface-muted);
  border-bottom: 1px solid var(--zfrp-border);
}

.line-viewer-pre {
  margin: 0;
  padding: 8px 0;
  overflow-x: auto;
  font-size: 12px;
  line-height: 1.5;
}

.line-code-row {
  display: flex;
  gap: 10px;
  padding: 1px 10px;
}

.line-code-active {
  background: color-mix(in srgb, var(--zfrp-warning) 18%, transparent);
  font-weight: 600;
}

.line-no {
  min-width: 28px;
  color: var(--zfrp-text-muted);
  user-select: none;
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

.import-drawer-body :deep(.n-card-header) {
  flex-wrap: wrap;
  gap: 6px;
}

.issue-summary-tags {
  margin-bottom: 10px;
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
