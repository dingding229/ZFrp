<script setup lang="ts">
import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  CheckCircle2,
  FileArchive,
  HardDrive,
  HelpCircle,
  KeyRound,
  Lock,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Upload,
  XCircle,
} from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NCheckbox,
  NDescriptions,
  NDescriptionsItem,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NProgress,
  NSpace,
  NSpin,
  NStep,
  NSteps,
  useMessage,
  type FormInst,
  type FormRules,
} from 'naive-ui'
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { ApiError } from '@/api/client'
import { useRealtimeStore } from '@/api/realtime'
import { ErrorAlert } from '@/components'
import { useViewport } from '@/composables/useViewport'
import { useSessionStore } from '@/stores/session'
import { formatBytes } from '@/utils/format'
import {
  isDiskSpaceError,
  MAX_RESTORE_REQUEST_BYTES,
  MULTIPART_OVERHEAD_RESERVE_BYTES,
  pollPanelRecovery,
  RestoreSubmissionError,
  startRestoreUpload,
  type HealthProbeState,
  type RestoreUploadTask,
  type UploadStage,
} from './backupApi'

const emit = defineEmits<{
  switchToList: []
}>()

const router = useRouter()
const session = useSessionStore()
const realtime = useRealtimeStore()
const message = useMessage()
const { isMobile } = useViewport()

type RestorePhase =
  | 'wizard'
  | 'uploading'
  | 'aborted_early'
  | 'outcome_uncertain'
  | 'error'
  | 'probing'
  | 'connected_unverified'
  | 'session_still_valid'
  | 'restart_timeout'
  | 'uncertain_timeout'

const phase = ref<RestorePhase>('wizard')
const currentStep = ref<number>(1)

// Step 1: 文件选择
const fileInputRef = ref<HTMLInputElement | null>(null)
const selectedFile = ref<File | null>(null)
const fileSelectionError = ref('')
const dragActive = ref(false)

// Step 2: 影响确认
const acknowledgedImpact = ref(false)

// Step 3: 身份与备份口令
const credentialsFormRef = ref<FormInst | null>(null)
const totpForcedByServer = ref(false)
const totpRetryHint = ref('')
const credentials = reactive({
  admin_password: '',
  totp_code: '',
  is_local_archive: false,
  passphrase: '',
})

// Step 4: 最终确认
const finalConfirmInput = ref('')

// 错误与字段校验状态
const restoreError = ref<unknown>(null)
const fieldErrors = ref<Record<string, string>>({})

// 上传状态
const uploadStage = ref<UploadStage>('idle')
const uploadProgress = reactive({
  loaded: 0,
  total: 0,
  percent: 0,
})
let activeUploadTask: RestoreUploadTask | null = null

// 健康核实 / 重启轮询状态
const has202 = ref(false)
const restartMessage = ref('')
const probeHadAuthIndeterminate = ref(false)
const probeState = reactive<HealthProbeState>({
  elapsedMs: 0,
  attempts: 0,
  sawDowntime: false,
  lastReadyKind: null,
  lastAuthKind: null,
  phaseText: '正在等待面板重启…',
})
let pollAbortController: AbortController | null = null

const needsTotp = computed(() => Boolean(session.me?.totp_enabled) || totpForcedByServer.value)

const maxFilePayloadBytes = MAX_RESTORE_REQUEST_BYTES - MULTIPART_OVERHEAD_RESERVE_BYTES

const credentialsRules: FormRules = {
  admin_password: [
    { required: true, message: '请输入当前管理员密码', trigger: ['blur', 'input'] },
  ],
  totp_code: [
    {
      validator: (_rule, value: string) => {
        if (!needsTotp.value) return true
        return value.trim().length > 0
      },
      message: '请输入 6 位两步验证码或一次性恢复码',
      trigger: ['blur', 'input'],
    },
  ],
  passphrase: [
    {
      validator: (_rule, value: string) => {
        if (credentials.is_local_archive) return true
        return value.length > 0
      },
      message: '请输入备份加密口令，或勾选下方“本机恢复前/迁移前备份”',
      trigger: ['blur', 'input'],
    },
  ],
}

const canConfirmFinal = computed(() => finalConfirmInput.value.trim() === '确认恢复')

const stepStatus = computed<'process' | 'finish' | 'error' | 'wait'>(() => {
  if (phase.value === 'error') return 'error'
  return 'process'
})

const errorGuidance = computed(() => {
  const err = restoreError.value
  if (!(err instanceof ApiError)) {
    return {
      kind: 'unknown' as const,
      title: '恢复未完成',
      summary: '发生未知错误，本次恢复请求未成功。',
      tips: ['请检查网络连接与面板日志后确认。'],
    }
  }

  if (err.code === 'invalid_backup') {
    return {
      kind: 'invalid_backup' as const,
      title: '备份校验失败',
      summary: err.message || '备份口令错误、文件损坏或备份来自更新版本。',
      tips: [
        '口令错误：请核对创建该备份时输入的加密口令（区分大小写）；若为“恢复前/迁移前”自动备份，请勾选“本机恢复前/迁移前备份”。',
        '文件损坏：备份文件传输或存储不完整，请重新下载原备份或对比 SHA-256 后再试。',
        '版本更新：该备份由比当前面板更高的版本生成，请先升级面板程序版本后再执行恢复。',
      ],
    }
  }

  if (err.code === 'payload_too_large' || err.status === 413) {
    return {
      kind: 'too_large' as const,
      title: '请求体积超过 1 GiB 上限',
      summary: err.message || '恢复请求总大小超过 1 GiB 上限，或被前置反向代理拦截。',
      tips: [
        '确认上传的是有效的 ZFrp 备份文件，且包含表单字段在内的总请求不超过 1 GiB。',
        '若面板部署在 Nginx 等反向代理后方，请检查 client_max_body_size 配置是否不小于 1g。',
      ],
    }
  }

  if (err.code === 'backup_busy' || err.status === 409) {
    return {
      kind: 'busy' as const,
      title: '已有备份或恢复任务正在进行',
      summary: err.message || '面板同时只允许执行一个备份或恢复任务。',
      tips: ['请先返回“备份列表”等待正在进行的任务完成，再重新尝试恢复。'],
    }
  }

  if (err.code === 'rate_limited' || err.status === 429) {
    return {
      kind: 'rate_limited' as const,
      title: '身份验证尝试过于频繁',
      summary: err.message || '连续验证失败触发了限速保护。',
      tips: ['请稍等片刻后重新核对当前管理员密码及新的两步验证码或未使用恢复码。'],
    }
  }

  if (isDiskSpaceError(err) || err.status >= 500) {
    return {
      kind: 'disk_or_server' as const,
      title: isDiskSpaceError(err) ? '服务器磁盘空间不足' : '服务器处理恢复失败',
      summary:
        err.message || '恢复阶段暂存上传文件或自动备份当前数据时失败，原数据保持不变。',
      tips: [
        '恢复流程需要额外空间同时保存上传文件和“恢复前”自动备份（至少预留备份文件 2 倍以上的可用磁盘空间）。',
        '请登录服务器检查数据目录所在磁盘剩余空间与写入权限，或在“备份列表”中删除不需要的旧备份后重试。',
      ],
    }
  }

  return {
    kind: 'other' as const,
    title: '恢复请求被拒绝',
    summary: err.message,
    tips: ['请根据上方错误说明检查后重试。'],
  }
})

/**
 * 清除未提交的表单密文输入（用于切换出恢复标签时，不影响已受理的后台恢复探测）。
 */
function clearUnsubmittedSecrets() {
  credentials.admin_password = ''
  credentials.totp_code = ''
  credentials.passphrase = ''
  finalConfirmInput.value = ''
  totpRetryHint.value = ''
  fieldErrors.value = {}
  if (phase.value === 'wizard' && currentStep.value === 4) {
    currentStep.value = 3
  }
}

/**
 * 离开页面或组件卸载时清理所有密码输入并中止未完成的探测/上传。
 */
function clearAllAndAbort() {
  activeUploadTask?.abort()
  activeUploadTask = null
  pollAbortController?.abort()
  pollAbortController = null
  clearUnsubmittedSecrets()
}

function triggerFilePicker() {
  fileInputRef.value?.click()
}

function acceptFile(file: File | null) {
  fileSelectionError.value = ''
  fieldErrors.value = {}
  if (!file) {
    selectedFile.value = null
    return
  }
  if (file.size === 0) {
    fileSelectionError.value = '所选备份文件为空（0 字节），请选择有效的备份文件'
    selectedFile.value = null
    return
  }
  if (file.size > maxFilePayloadBytes) {
    fileSelectionError.value = `文件大小为 ${formatBytes(file.size)}，加上表单字段将超过 1 GiB 的整体请求上限`
    selectedFile.value = null
    return
  }
  selectedFile.value = file
}

function handleFileInputChange(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0] ?? null
  acceptFile(file)
  input.value = ''
}

function handleDrop(event: DragEvent) {
  dragActive.value = false
  const file = event.dataTransfer?.files?.[0] ?? null
  acceptFile(file)
}

function clearSelectedFile() {
  selectedFile.value = null
  fileSelectionError.value = ''
  if (fileInputRef.value) {
    fileInputRef.value.value = ''
  }
}

function handleLocalArchiveToggle(checked: boolean) {
  credentials.is_local_archive = checked
  if (checked) {
    credentials.passphrase = ''
  }
  if (fieldErrors.value.passphrase) {
    const next = { ...fieldErrors.value }
    delete next.passphrase
    fieldErrors.value = next
  }
}

function nextFromStep1() {
  fileSelectionError.value = ''
  if (!selectedFile.value) {
    fileSelectionError.value = '请先选择要恢复的备份文件'
    return
  }
  currentStep.value = 2
}

function nextFromStep2() {
  if (!acknowledgedImpact.value) return
  currentStep.value = 3
}

async function nextFromStep3() {
  restoreError.value = null
  fieldErrors.value = {}
  try {
    await credentialsFormRef.value?.validate()
  } catch {
    return
  }
  currentStep.value = 4
}

function mapValidationFields(err: ApiError): boolean {
  const mapped: Record<string, string> = {}
  for (const item of err.fields) {
    if (item.field && !mapped[item.field]) {
      mapped[item.field] = item.message
    }
    if (item.field === 'totp_code') {
      totpForcedByServer.value = true
    }
  }
  fieldErrors.value = mapped

  if (mapped.admin_password || mapped.totp_code || mapped.passphrase) {
    phase.value = 'wizard'
    currentStep.value = 3
    return true
  }
  if (mapped.file) {
    phase.value = 'wizard'
    currentStep.value = 1
    return true
  }
  return false
}

async function beginHealthPolling(options: { has202: boolean; timeoutMs?: number }) {
  pollAbortController?.abort()
  pollAbortController = new AbortController()
  has202.value = options.has202
  phase.value = 'probing'
  probeHadAuthIndeterminate.value = false
  probeState.elapsedMs = 0
  probeState.attempts = 0
  probeState.sawDowntime = false
  probeState.lastReadyKind = null
  probeState.lastAuthKind = null
  probeState.phaseText = options.has202
    ? '已收到 202 受理响应，正在检测面板重启…'
    : '正在核实面板连通状态…'

  const outcome = await pollPanelRecovery({
    has202: options.has202,
    timeoutMs: options.timeoutMs ?? 90_000,
    signal: pollAbortController.signal,
    onTick: (tick) => {
      probeState.elapsedMs = tick.elapsedMs
      probeState.attempts = tick.attempts
      probeState.sawDowntime = tick.sawDowntime
      probeState.lastReadyKind = tick.lastReadyKind
      probeState.lastAuthKind = tick.lastAuthKind
      probeState.phaseText = tick.phaseText
    },
  })

  if (outcome === 'recovered') {
    session.clearSession()
    message.success('服务已恢复，请重新登录')
    await router.replace({ name: 'login' })
  } else if (outcome === 'session_still_valid') {
    phase.value = 'session_still_valid'
  } else if (outcome === 'connected_unverified') {
    phase.value = 'connected_unverified'
  } else if (outcome === 'restart_auth_indeterminate') {
    probeHadAuthIndeterminate.value = true
    phase.value = 'restart_timeout'
  } else if (outcome === 'restart_timeout') {
    phase.value = 'restart_timeout'
  } else if (outcome === 'uncertain_timeout') {
    phase.value = 'uncertain_timeout'
  }
}

async function startRestore() {
  if (!selectedFile.value || !canConfirmFinal.value) return
  restoreError.value = null
  fieldErrors.value = {}
  totpRetryHint.value = ''
  has202.value = false
  phase.value = 'uploading'
  uploadStage.value = 'transferring'
  uploadProgress.loaded = 0
  uploadProgress.total = selectedFile.value.size
  uploadProgress.percent = 0

  const task = startRestoreUpload(
    {
      adminPassword: credentials.admin_password,
      totpCode: needsTotp.value ? credentials.totp_code.trim() : undefined,
      passphrase: credentials.is_local_archive ? '' : credentials.passphrase,
      file: selectedFile.value,
    },
    {
      onProgress: (p) => {
        uploadProgress.loaded = p.loaded
        uploadProgress.total = p.total
        uploadProgress.percent = p.percent
      },
      onStageChange: (stage) => {
        uploadStage.value = stage
      },
      onUnauthorized: () => {
        session.clearSession()
        void router.replace({
          name: 'login',
          query: { redirect: router.currentRoute.value.fullPath },
        })
      },
    },
  )
  activeUploadTask = task

  try {
    const accepted = await task.promise
    activeUploadTask = null
    has202.value = true
    restartMessage.value = accepted.message
    clearUnsubmittedSecrets()
    realtime.disconnect()
    await beginHealthPolling({ has202: true, timeoutMs: 90_000 })
  } catch (err) {
    activeUploadTask = null

    const submissionErr = err instanceof RestoreSubmissionError ? err : null
    const apiErr = submissionErr ? submissionErr.apiError : err
    const errStage = submissionErr ? submissionErr.stage : 'failed_definitive'
    restoreError.value = apiErr

    // 失败重试时清掉已提交的 2FA 验证码，避免重放旧验证码
    if (credentials.totp_code.length > 0) {
      credentials.totp_code = ''
      if (needsTotp.value) {
        totpRetryHint.value = '上次提交的验证码/恢复码已清空，重试时请输入新的 6 位动态验证码或尚未使用的恢复码。'
      }
    }

    if (errStage === 'aborted_before_upload_end') {
      phase.value = 'aborted_early'
      return
    }

    if (errStage === 'outcome_uncertain') {
      phase.value = 'outcome_uncertain'
      return
    }

    if (apiErr instanceof ApiError && apiErr.status === 422 && apiErr.code === 'validation_failed') {
      if (mapValidationFields(apiErr)) {
        return
      }
    }

    phase.value = 'error'
  }
}

function cancelOrStopWaiting() {
  activeUploadTask?.abort()
}

function retryFromError(targetStep: number) {
  restoreError.value = null
  fieldErrors.value = {}
  phase.value = 'wizard'
  currentStep.value = targetStep
}

function resetWizardToStart() {
  restoreError.value = null
  fieldErrors.value = {}
  has202.value = false
  acknowledgedImpact.value = false
  phase.value = 'wizard'
  currentStep.value = 1
}

function reloadPage() {
  window.location.reload()
}

function goLoginManually() {
  clearAllAndAbort()
  session.clearSession()
  void router.replace({ name: 'login' })
}

onMounted(() => {
  if (session.me === null) {
    void session.load()
  }
})

onUnmounted(() => {
  clearAllAndAbort()
})

defineExpose({
  clearUnsubmittedSecrets,
  clearSecrets: clearAllAndAbort,
})
</script>

<template>
  <div class="restore-panel">
    <!-- 向导模式 -->
    <template v-if="phase === 'wizard'">
      <NAlert type="error" title="高风险操作提醒">
        <template #icon>
          <NIcon :component="ShieldAlert" />
        </template>
        从备份恢复会用备份文件中的数据库和主密钥<strong>整体替换当前面板数据</strong>，并触发面板重启。请按以下步骤核对确认后再执行。
      </NAlert>

      <NCard size="small">
        <NSteps
          :current="currentStep"
          :status="stepStatus"
          :vertical="isMobile"
          size="small"
          class="restore-steps"
        >
          <NStep title="选择文件" description="选取 .zfrpbak 备份包" />
          <NStep title="了解影响" description="确认重启与状态变更" />
          <NStep title="身份与口令" description="管理员验证与备份口令" />
          <NStep title="最终确认" description="核对信息并开始恢复" />
        </NSteps>

        <ErrorAlert :error="restoreError" class="restore-top-error" />

        <!-- Step 1: 选择文件 -->
        <div v-if="currentStep === 1" class="step-body">
          <input
            ref="fileInputRef"
            type="file"
            accept=".zfrpbak,application/octet-stream,*/*"
            class="sr-only"
            aria-label="选择备份文件"
            @change="handleFileInputChange"
          />

          <div
            class="dropzone"
            :class="{ 'dropzone-active': dragActive }"
            @dragover.prevent="dragActive = true"
            @dragleave.prevent="dragActive = false"
            @drop.prevent="handleDrop"
          >
            <NIcon :component="FileArchive" :size="32" class="dropzone-icon" aria-hidden="true" />
            <p class="dropzone-title">
              {{ selectedFile ? '已选择备份文件' : '拖拽备份文件到此区域，或点击下方按钮选取' }}
            </p>
            <p class="dropzone-hint">
              支持由 ZFrp 导出的加密备份文件；整个上传请求（含文件与表单字段）上限为 1 GiB，服务端单次上传窗口为 15 分钟。
            </p>

            <NSpace justify="center">
              <NButton type="primary" secondary @click="triggerFilePicker">
                <template #icon>
                  <NIcon :component="Upload" />
                </template>
                {{ selectedFile ? '重新选择文件' : '选择备份文件' }}
              </NButton>
              <NButton v-if="selectedFile" quaternary @click="clearSelectedFile">清除</NButton>
            </NSpace>
          </div>

          <NCard v-if="selectedFile" size="small" embedded class="selected-file-card">
            <div class="selected-file-row">
              <span class="selected-file-name mono">{{ selectedFile.name }}</span>
              <span class="selected-file-size mono">{{ formatBytes(selectedFile.size) }}</span>
            </div>
          </NCard>

          <NAlert
            v-if="fileSelectionError || fieldErrors.file"
            type="error"
            class="step-inline-alert"
          >
            {{ fileSelectionError || fieldErrors.file }}
          </NAlert>

          <div class="step-footer">
            <NButton type="primary" :disabled="!selectedFile" @click="nextFromStep1">
              下一步：确认恢复影响
              <template #icon>
                <NIcon :component="ArrowRight" />
              </template>
            </NButton>
          </div>
        </div>

        <!-- Step 2: 说明影响 -->
        <div v-else-if="currentStep === 2" class="step-body">
          <NAlert type="warning" title="执行恢复前请仔细阅读以下全部影响">
            <template #icon>
              <NIcon :component="AlertTriangle" />
            </template>
            <ul class="impact-list">
              <li>
                <strong>当前数据会先自动备份：</strong>
                正式替换前，面板会先以<strong>切换后的活动主密钥</strong>创建一份“恢复前（<span class="mono">pre_restore</span>）”安全归档（包含切换前状态及旧密钥），保存在服务器备份目录中。
              </li>
              <li>
                <strong>恢复后所有人需要重新登录：</strong>
                所有在线管理会话将被立即清空，恢复完成后需使用账号凭证重新登录面板。
              </li>
              <li>
                <strong>密码、恢复码与定时口令将变回备份时的状态：</strong>
                备份点之后修改过的管理员密码、两步验证设置、当时有效的恢复码以及定时备份加密口令均会回退到该备份创建时的状态。
              </li>
              <li>
                <strong>旧注册码、待生效凭证及未结束命令/升级任务会失效：</strong>
                备份中残留的旧注册码、待启用节点凭证（<span class="mono">pending</span>）、未完成的节点命令以及进行中的版本升级任务在恢复后将全部失效。
              </li>
              <li>
                <strong>设备重连与旧节点可能重新出现：</strong>
                备份之后新接入或更换过凭证的设备需使用新注册码重新接入；<strong>快照中已记录的旧节点在恢复后可能重新连入</strong>（已有的本机吊销记录仍保留），如不再信任旧节点请及时检查并吊销其凭证；备份后新建的实例会保留在设备上并标为“未记录的实例”，不会自动删除。
              </li>
              <li>
                <strong>面板会重启以应用数据：</strong>
                重启期间控制台短暂无法访问，节点上正在运行的 frp 隧道进程不会中断。
              </li>
            </ul>
          </NAlert>

          <div class="impact-ack-box">
            <NCheckbox v-model:checked="acknowledgedImpact">
              我已了解以上全部恢复影响，并确认继续操作
            </NCheckbox>
          </div>

          <div class="step-footer">
            <NButton @click="currentStep = 1">
              <template #icon>
                <NIcon :component="ArrowLeft" />
              </template>
              上一步
            </NButton>
            <NButton type="primary" :disabled="!acknowledgedImpact" @click="nextFromStep2">
              下一步：身份与备份口令
              <template #icon>
                <NIcon :component="ArrowRight" />
              </template>
            </NButton>
          </div>
        </div>

        <!-- Step 3: 输入管理员密码、两步验证码/恢复码、备份口令 -->
        <div v-else-if="currentStep === 3" class="step-body">
          <NForm
            ref="credentialsFormRef"
            :model="credentials"
            :rules="credentialsRules"
            label-placement="top"
            @submit.prevent="nextFromStep3"
          >
            <NFormItem
              label="当前管理员密码"
              path="admin_password"
              :label-props="{ for: 'restore-admin-password' }"
              :validation-status="fieldErrors.admin_password ? 'error' : undefined"
              :feedback="fieldErrors.admin_password || '需要验证当前正在登录的管理员密码'"
            >
              <NInput
                v-model:value="credentials.admin_password"
                type="password"
                show-password-on="click"
                placeholder="请输入当前管理员密码"
                :input-props="{
                  id: 'restore-admin-password',
                  autocomplete: 'current-password',
                }"
              >
                <template #prefix>
                  <NIcon :component="Lock" />
                </template>
              </NInput>
            </NFormItem>

            <NFormItem
              v-if="needsTotp"
              label="两步验证码或一次性恢复码"
              path="totp_code"
              :label-props="{ for: 'restore-totp-code' }"
              :validation-status="fieldErrors.totp_code ? 'error' : undefined"
              :feedback="
                fieldErrors.totp_code ||
                totpRetryHint ||
                '当前管理员已开启两步验证，请输入 6 位动态验证码或尚未使用的恢复码（默认遮挡显示）'
              "
            >
              <NInput
                v-model:value="credentials.totp_code"
                type="password"
                show-password-on="click"
                placeholder="6 位数字验证码或一次性恢复码"
                class="mono"
                :input-props="{ id: 'restore-totp-code', autocomplete: 'one-time-code' }"
              >
                <template #prefix>
                  <NIcon :component="KeyRound" />
                </template>
              </NInput>
            </NFormItem>

            <div class="local-archive-toggle">
              <NCheckbox
                :checked="credentials.is_local_archive"
                @update:checked="handleLocalArchiveToggle"
              >
                这是本机自动生成的恢复前 / 迁移前备份（无需输入备份口令）
              </NCheckbox>
            </div>

            <NFormItem
              label="备份加密口令"
              path="passphrase"
              :label-props="{ for: 'restore-passphrase' }"
              :validation-status="fieldErrors.passphrase ? 'error' : undefined"
              :feedback="
                fieldErrors.passphrase ||
                (credentials.is_local_archive
                  ? '已勾选本机自动备份模式，提交时将使用空口令并由面板主密钥解密'
                  : '请输入创建该备份时设置的加密口令')
              "
            >
              <NInput
                v-model:value="credentials.passphrase"
                type="password"
                show-password-on="click"
                :placeholder="
                  credentials.is_local_archive
                    ? '本机自动备份无需填写口令'
                    : '请输入备份文件的解密口令'
                "
                :input-props="{ id: 'restore-passphrase', autocomplete: 'off' }"
                :disabled="credentials.is_local_archive"
              />
            </NFormItem>

            <div class="step-footer">
              <NButton @click="currentStep = 2">
                <template #icon>
                  <NIcon :component="ArrowLeft" />
                </template>
                上一步
              </NButton>
              <NButton type="primary" attr-type="submit">
                下一步：最终确认
                <template #icon>
                  <NIcon :component="ArrowRight" />
                </template>
              </NButton>
            </div>
          </NForm>
        </div>

        <!-- Step 4: 最终确认 -->
        <div v-else class="step-body">
          <NDescriptions
            bordered
            :column="1"
            label-placement="left"
            size="small"
            class="summary-descriptions"
          >
            <NDescriptionsItem label="待恢复备份文件">
              <span class="mono">{{ selectedFile?.name }}</span>
              <span v-if="selectedFile" class="muted-inline mono">
                （{{ formatBytes(selectedFile.size) }}）
              </span>
            </NDescriptionsItem>
            <NDescriptionsItem label="管理员身份核对">
              已填写管理员密码{{ needsTotp ? '与两步验证码 / 恢复码' : '' }}
            </NDescriptionsItem>
            <NDescriptionsItem label="解密方式">
              {{
                credentials.is_local_archive
                  ? '本机恢复前 / 迁移前自动备份（主密钥解密）'
                  : '手动输入备份加密口令'
              }}
            </NDescriptionsItem>
            <NDescriptionsItem label="恢复前保护">
              系统将先以切换后的活动主密钥自动备份当前数据，再执行替换并重启
            </NDescriptionsItem>
          </NDescriptions>

          <NAlert type="error" title="最终操作确认">
            点击“开始恢复”后将立即上传并校验备份包。校验通过后面板会立刻重启以切换到备份数据，当前页面输入的口令也将从内存中清空。
          </NAlert>

          <NFormItem
            label="请输入“确认恢复”以激活执行按钮"
            :label-props="{ for: 'restore-final-confirm' }"
          >
            <NInput
              v-model:value="finalConfirmInput"
              placeholder="确认恢复"
              :input-props="{ id: 'restore-final-confirm', autocomplete: 'off' }"
              @keydown.enter="canConfirmFinal && startRestore()"
            />
          </NFormItem>

          <div class="step-footer">
            <NButton @click="currentStep = 3">
              <template #icon>
                <NIcon :component="ArrowLeft" />
              </template>
              上一步
            </NButton>
            <NButton type="error" :disabled="!canConfirmFinal" @click="startRestore">
              开始恢复
            </NButton>
          </div>
        </div>
      </NCard>
    </template>

    <!-- 上传与等待服务器处理阶段（用真实 upload.onload 区分传输中与等待服务器） -->
    <NCard v-else-if="phase === 'uploading'" size="small" class="status-card">
      <div class="status-panel">
        <div class="status-header">
          <NSpin size="small" />
          <h2 class="status-title">
            {{
              uploadStage === 'awaiting_server'
                ? '已传完，正在等待服务器校验与处理…'
                : '正在传输备份文件…'
            }}
          </h2>
        </div>

        <NProgress
          type="line"
          :percentage="uploadStage === 'awaiting_server' ? 100 : uploadProgress.percent"
          :indicator-placement="'inside'"
          processing
        />

        <div class="upload-stats mono">
          <span>
            已发送 {{ formatBytes(uploadProgress.loaded) }} / {{ formatBytes(uploadProgress.total) }}
          </span>
          <span>{{ uploadStage === 'awaiting_server' ? '100%（等待响应）' : `${uploadProgress.percent}%` }}</span>
        </div>

        <p class="status-hint">
          {{
            uploadStage === 'awaiting_server'
              ? '文件已全部发送到网络，服务端可能正在核对身份、校验归档、创建恢复前安全备份或写入重启标记。此时点击“停止等待”无法撤销服务端已开始的提交，请耐心等待或先核实状态。'
              : '表单字段已按安全顺序提交，传输尚未结束。此时取消可安全中止本次上传。'
          }}
        </p>

        <div class="status-actions">
          <NButton type="error" secondary @click="cancelOrStopWaiting">
            {{ uploadStage === 'awaiting_server' ? '停止等待响应' : '取消上传' }}
          </NButton>
        </div>
      </div>
    </NCard>

    <!-- 传输尚未结束前取消 -->
    <NCard v-else-if="phase === 'aborted_early'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="info" title="已取消上传（传输未完成）">
          <p class="error-summary">
            您在文件发送完成前取消了上传，服务端不会受理不完整的备份请求，当前面板数据未被修改。
          </p>
          <p v-if="totpRetryHint" class="error-summary">{{ totpRetryHint }}</p>
        </NAlert>

        <div class="status-actions">
          <NButton type="primary" @click="retryFromError(needsTotp ? 3 : 4)">
            {{ needsTotp ? '返回重新输入验证码后重试' : '返回最终确认' }}
          </NButton>
          <NButton quaternary @click="retryFromError(1)">重新选择文件</NButton>
        </div>
      </div>
    </NCard>

    <!-- 传完后取消 / 断网 / 代理超时 / 502 / 504：结果待确认，先引导核实，不直接给盲重试 -->
    <NCard v-else-if="phase === 'outcome_uncertain'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="warning" title="结果待确认：尚未收到服务端明确答复">
          <template #icon>
            <NIcon :component="HelpCircle" />
          </template>
          <p class="error-summary">
            备份数据已发送或连接在等待期间中断，但浏览器未收到明确的 202 受理或失败响应。
            <strong>请勿假设数据未修改，也不要立即盲目重新上传恢复</strong>，以免与可能正在进行的重启或切换发生冲突。
          </p>
          <ul class="error-tips">
            <li>点击下方“核实面板状态”，检测面板当前是否正在重启或仍可连通；</li>
            <li>如面板仍在线，建议前往“备份列表”查看是否新生成了“恢复前（pre_restore）”备份，并结合服务器日志与数据目录中的 <span class="mono">restore-pending</span> 状态核实。</li>
          </ul>
        </NAlert>

        <ErrorAlert :error="restoreError" />

        <div class="status-actions">
          <NButton type="primary" @click="beginHealthPolling({ has202: false, timeoutMs: 30_000 })">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            核实面板状态
          </NButton>
          <NButton secondary @click="emit('switchToList')">前往备份列表核实</NButton>
        </div>
      </div>
    </NCard>

    <!-- 明确的服务端错误（422 invalid_backup、413、409、429、500/507 等） -->
    <NCard v-else-if="phase === 'error'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="error" :title="errorGuidance.title">
          <template #icon>
            <NIcon :component="errorGuidance.kind === 'disk_or_server' ? HardDrive : XCircle" />
          </template>
          <p class="error-summary">{{ errorGuidance.summary }}</p>
          <ul class="error-tips">
            <li v-for="(tip, idx) in errorGuidance.tips" :key="idx">{{ tip }}</li>
          </ul>
        </NAlert>

        <ErrorAlert :error="restoreError" />

        <div class="status-actions">
          <NButton
            v-if="errorGuidance.kind === 'invalid_backup'"
            type="primary"
            @click="retryFromError(3)"
          >
            修改备份口令
          </NButton>
          <NButton
            v-if="errorGuidance.kind === 'invalid_backup' || errorGuidance.kind === 'too_large'"
            secondary
            @click="retryFromError(1)"
          >
            重新选择文件
          </NButton>
          <NButton
            v-if="errorGuidance.kind === 'busy'"
            type="primary"
            @click="emit('switchToList')"
          >
            返回备份列表
          </NButton>
          <NButton
            v-if="errorGuidance.kind !== 'invalid_backup'"
            secondary
            @click="retryFromError(needsTotp ? 3 : 4)"
          >
            <template #icon>
              <NIcon :component="RotateCcw" />
            </template>
            {{ needsTotp ? '返回核对验证码并重试' : '返回最终确认重试' }}
          </NButton>
          <NButton quaternary @click="retryFromError(3)">修改密码或口令</NButton>
        </div>
      </div>
    </NCard>

    <!-- 202 后正在重启 或 未收到 202 时的状态核实 -->
    <NCard v-else-if="phase === 'probing'" size="small" class="status-card">
      <div class="status-panel" role="status" aria-live="polite">
        <div class="status-header">
          <NSpin size="small" />
          <h2 class="status-title">
            {{ has202 ? '正在重启' : '正在核实面板状态' }}
          </h2>
        </div>

        <p class="status-hint">
          {{
            has202
              ? '面板已返回 202 并开始重启切换。只有确认服务重新启动且旧会话被 ZFrp 拒绝后，才会提示您重新登录。'
              : '正在向面板请求就绪检查以确认当前状态，不会改变您的登录态。'
          }}
        </p>

        <NAlert v-if="has202 && restartMessage" type="info" title="恢复生效提示">
          {{ restartMessage }}
        </NAlert>

        <div class="probe-status-box">
          <span>{{ probeState.phaseText }}</span>
          <span class="mono">
            已检测 {{ probeState.attempts }} 次（{{ Math.floor(probeState.elapsedMs / 1000) }} 秒）
          </span>
        </div>
      </div>
    </NCard>

    <!-- 未收到 202 但面板已连通：绝不宣告恢复成功，也不自动登出 -->
    <NCard v-else-if="phase === 'connected_unverified'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="warning" title="面板已连通，但无法确认恢复是否执行">
          <template #icon>
            <NIcon :component="HelpCircle" />
          </template>
          <p class="error-summary">
            当前 ZFrp 面板服务可以正常响应，但此前未收到过 202 受理确认，前端无法确认刚才提交的恢复是否已执行或被回退，已保留您当前的页面状态且不会自动登出。
          </p>
          <ul class="error-tips">
            <li>前往“备份列表”核实是否生成了新的“恢复前（<span class="mono">pre_restore</span>）”自动备份或列表内容是否与备份前一致；</li>
            <li>登录服务器查看面板日志及数据目录中是否遗留 <span class="mono">restore-pending</span> 或 <span class="mono">restore-previous-*</span> 目录；</li>
            <li>点击“刷新页面”可重新核对登录会话是否仍有效。</li>
          </ul>
        </NAlert>

        <div class="status-actions">
          <NButton type="primary" @click="emit('switchToList')">前往备份列表核实</NButton>
          <NButton secondary @click="reloadPage">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            刷新页面
          </NButton>
          <NButton quaternary @click="resetWizardToStart">确认未恢复，重新开始</NButton>
        </div>
      </div>
    </NCard>

    <!-- 收到 202 且观测到服务重启，但旧会话仍然有效 -->
    <NCard v-else-if="phase === 'session_still_valid'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="error" title="服务已恢复重启，但旧会话仍有效（恢复可能未生效）">
          <template #icon>
            <NIcon :component="AlertTriangle" />
          </template>
          <p class="error-summary">
            面板已经历重启并重新就绪，但当前登录会话仍被 ZFrp 接受。正常恢复会清空全部会话，因此本次恢复可能未生效或被回退。
          </p>
          <ul class="error-tips">
            <li>请立即查看服务器面板启动日志，排查数据库替换与启动阶段是否有报错；</li>
            <li>检查数据目录中的 <span class="mono">restore-pending</span> 与 <span class="mono">restore-previous-*</span> 状态，避免在未确认前继续修改数据。</li>
          </ul>
        </NAlert>

        <div class="status-actions">
          <NButton type="primary" @click="emit('switchToList')">查看备份列表</NButton>
          <NButton secondary @click="beginHealthPolling({ has202: true, timeoutMs: 30_000 })">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            重新核对状态
          </NButton>
        </div>
      </div>
    </NCard>

    <!-- 收到 202 后健康轮询超时 -->
    <NCard v-else-if="phase === 'restart_timeout'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="warning" title="等待面板重启超时">
          <template #icon>
            <NIcon :component="AlertTriangle" />
          </template>
          <p class="error-summary">
            {{
              probeHadAuthIndeterminate
                ? '面板就绪接口已有响应，但会话核对请求收到了非 ZFrp 响应（例如前置反向代理返回 401/502），暂无法确认旧会话是否失效。'
                : '服务端此前已受理恢复请求（202），但超过预期时间仍未完成重启或未通过就绪与会话核对。'
            }}
          </p>
          <ul class="error-tips">
            <li>
              确认容器或系统服务已配置自动重启（如 Docker <span class="mono">restart: unless-stopped</span> 或 systemd）；若进程退出后未自动拉起，请手动启动面板服务。
            </li>
            <li>
              查看面板启动日志，确认应用 <span class="mono">restore-pending</span> 与数据库迁移过程中无磁盘空间不足或文件权限异常。
            </li>
            <li v-if="probeHadAuthIndeterminate">
              检查前置反向代理（Nginx / Caddy 等）是否返回了代理层的 401 或 502，确认代理后端已指向新的面板进程。
            </li>
          </ul>
        </NAlert>

        <div class="status-actions">
          <NButton type="primary" @click="beginHealthPolling({ has202: true, timeoutMs: 60_000 })">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            继续检测连接
          </NButton>
          <NButton secondary @click="goLoginManually">
            <template #icon>
              <NIcon :component="CheckCircle2" />
            </template>
            手动前往登录页
          </NButton>
        </div>
      </div>
    </NCard>

    <!-- 未收到 202 的核实超时 -->
    <NCard v-else-if="phase === 'uncertain_timeout'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="warning" title="核实面板状态超时">
          <template #icon>
            <NIcon :component="AlertTriangle" />
          </template>
          <p class="error-summary">
            在超时时间内未能与 ZFrp 面板建立就绪连接，且此前未收到 202 受理确认，因此无法判断恢复是否发生。
          </p>
          <ul class="error-tips">
            <li>检查面板容器或进程当前是否正在运行，并查看面板启动与运行日志；</li>
            <li>确认服务器磁盘空间与前置反向代理转发正常后再继续操作。</li>
          </ul>
        </NAlert>

        <div class="status-actions">
          <NButton type="primary" @click="beginHealthPolling({ has202: false, timeoutMs: 30_000 })">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            继续核实面板状态
          </NButton>
          <NButton secondary @click="reloadPage">刷新当前页面</NButton>
        </div>
      </div>
    </NCard>
  </div>
</template>

<style scoped>
.restore-panel {
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-width: 0;
}

.restore-steps {
  margin-bottom: 18px;
}

.restore-top-error {
  margin-bottom: 12px;
}

.step-body {
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-width: 0;
}

.dropzone {
  border: 1px dashed var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  border-radius: 8px;
  padding: 24px 16px;
  text-align: center;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  transition: border-color 0.15s ease, background-color 0.15s ease;
}

.dropzone-active {
  border-color: var(--zfrp-accent);
}

.dropzone-icon {
  color: var(--zfrp-accent);
}

.dropzone-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
  color: var(--zfrp-text);
}

.dropzone-hint {
  margin: 0 0 6px;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.selected-file-card {
  min-width: 0;
}

.selected-file-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.selected-file-name {
  font-weight: 600;
  overflow-wrap: anywhere;
}

.selected-file-size {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.step-inline-alert {
  margin-top: 2px;
}

.impact-list {
  margin: 0;
  padding-left: 18px;
  display: flex;
  flex-direction: column;
  gap: 8px;
  font-size: 13px;
  line-height: 1.6;
}

.impact-ack-box {
  padding: 12px;
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
}

.local-archive-toggle {
  margin-bottom: 14px;
}

.summary-descriptions {
  min-width: 0;
}

.muted-inline {
  color: var(--zfrp-text-muted);
  font-size: 13px;
}

.step-footer {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 10px;
  padding-top: 8px;
  border-top: 1px solid var(--zfrp-border);
}

.status-card {
  min-width: 0;
}

.status-panel {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.status-header {
  display: flex;
  align-items: center;
  gap: 10px;
}

.status-title {
  margin: 0;
  font-size: 17px;
  font-weight: 600;
  color: var(--zfrp-text);
}

.upload-stats {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 8px;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.status-hint {
  margin: 0;
  font-size: 13px;
  line-height: 1.6;
  color: var(--zfrp-text-muted);
}

.probe-status-box {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 10px 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  font-size: 13px;
}

.error-summary {
  margin: 0 0 6px;
  overflow-wrap: anywhere;
}

.error-tips {
  margin: 0;
  padding-left: 18px;
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 13px;
  line-height: 1.55;
}

.status-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

@media (max-width: 767px) {
  .step-footer :deep(.n-button),
  .status-actions :deep(.n-button) {
    flex: 1 1 140px;
  }
}
</style>
