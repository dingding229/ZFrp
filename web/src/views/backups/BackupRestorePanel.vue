<script setup lang="ts">
import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  CheckCircle2,
  FileArchive,
  HardDrive,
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
  MAX_RESTORE_BYTES,
  pollPanelRecovery,
  startRestoreUpload,
  type HealthProbeState,
  type RestoreUploadTask,
} from './backupApi'

const emit = defineEmits<{
  switchToList: []
}>()

const router = useRouter()
const session = useSessionStore()
const realtime = useRealtimeStore()
const message = useMessage()
const { isMobile } = useViewport()

type RestorePhase = 'wizard' | 'uploading' | 'error' | 'restarting' | 'restart_timeout'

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
const uploadProgress = reactive({
  loaded: 0,
  total: 0,
  percent: 0,
})
let activeUploadTask: RestoreUploadTask | null = null

// 重启轮询状态
const restartMessage = ref('')
const probeState = reactive<HealthProbeState>({
  elapsedMs: 0,
  attempts: 0,
  sawDowntime: false,
  phaseText: '正在等待面板重启…',
})
let pollAbortController: AbortController | null = null

const needsTotp = computed(() => Boolean(session.me?.totp_enabled) || totpForcedByServer.value)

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
      summary: '发生未知错误，当前面板数据未被修改。',
      tips: ['请检查网络连接与浏览器控制台信息后重试。'],
    }
  }

  if (err.code === 'upload_aborted') {
    return {
      kind: 'aborted' as const,
      title: '已取消上传',
      summary: '恢复包上传已取消，当前面板数据未被修改。',
      tips: ['您可以重新点击“开始恢复”继续上传，或返回修改文件与凭证。'],
    }
  }

  if (err.code === 'network_error' || err.code === 'request_timeout') {
    return {
      kind: 'interrupted' as const,
      title: '上传或连接已中断',
      summary: err.message,
      tips: [
        '如果文件仍在上传中途断网，当前数据不会被修改，可直接重新上传。',
        '如果文件已传完且面板在后台触发了重启，可点击“检测面板状态”确认是否已进入恢复流程。',
      ],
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
      title: '备份文件过大（超过上传限制）',
      summary: err.message || '恢复上传超过 1 GiB 上限，或被前置反向代理拦截。',
      tips: [
        '确认上传的是有效的 ZFrp 备份文件且大小不超过 1 GiB。',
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
      tips: ['请稍等片刻后重新核对当前管理员密码及两步验证码 / 恢复码。'],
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
    title: '恢复请求失败',
    summary: err.message,
    tips: ['请根据上方错误说明检查后重试。'],
  }
})

function clearSecrets() {
  activeUploadTask?.abort()
  activeUploadTask = null
  pollAbortController?.abort()
  pollAbortController = null

  credentials.admin_password = ''
  credentials.totp_code = ''
  credentials.passphrase = ''
  finalConfirmInput.value = ''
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
  if (file.size > MAX_RESTORE_BYTES) {
    fileSelectionError.value = `文件大小为 ${formatBytes(file.size)}，超过了 1 GiB 的最大上传限制`
    selectedFile.value = null
    return
  }
  selectedFile.value = file
}

function handleFileInputChange(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0] ?? null
  acceptFile(file)
  // 重置 input value，保证重复选择同一文件时仍触发 change 事件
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

function mapValidationFields(err: ApiError) {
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

  // 按错误字段定位到对应步骤以便用户立即修正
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

async function beginHealthPolling(timeoutMs = 90_000) {
  pollAbortController?.abort()
  pollAbortController = new AbortController()
  phase.value = 'restarting'
  probeState.elapsedMs = 0
  probeState.attempts = 0
  probeState.sawDowntime = false
  probeState.phaseText = '正在等待面板关闭旧服务…'

  const outcome = await pollPanelRecovery({
    timeoutMs,
    signal: pollAbortController.signal,
    onTick: (tick) => {
      probeState.elapsedMs = tick.elapsedMs
      probeState.attempts = tick.attempts
      probeState.sawDowntime = tick.sawDowntime
      probeState.phaseText = tick.phaseText
    },
  })

  if (outcome === 'recovered') {
    session.clearSession()
    message.success('面板已恢复并重启完成，请重新登录')
    await router.replace({ name: 'login' })
  } else if (outcome === 'timeout') {
    phase.value = 'restart_timeout'
  }
}

async function startRestore() {
  if (!selectedFile.value || !canConfirmFinal.value) return
  restoreError.value = null
  fieldErrors.value = {}
  phase.value = 'uploading'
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
    restartMessage.value = accepted.message
    clearSecrets()
    realtime.disconnect()
    await beginHealthPolling(90_000)
  } catch (err) {
    activeUploadTask = null
    restoreError.value = err

    if (err instanceof ApiError && err.status === 422 && err.code === 'validation_failed') {
      if (mapValidationFields(err)) {
        return
      }
    }

    phase.value = 'error'
  }
}

function cancelUpload() {
  activeUploadTask?.abort()
}

function retryFromError(targetStep: number) {
  restoreError.value = null
  fieldErrors.value = {}
  phase.value = 'wizard'
  currentStep.value = targetStep
}

function goLoginManually() {
  clearSecrets()
  session.clearSession()
  void router.replace({ name: 'login' })
}

onMounted(() => {
  if (session.me === null) {
    void session.load()
  }
})

onUnmounted(() => {
  clearSecrets()
})

defineExpose({
  clearSecrets,
  isBusy: () => phase.value === 'uploading' || phase.value === 'restarting',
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
            <p class="dropzone-hint">支持由 ZFrp 导出的加密备份文件，单文件上限 1 GiB。</p>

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
          <NAlert type="warning" title="执行恢复前请仔细阅读以下影响">
            <template #icon>
              <NIcon :component="AlertTriangle" />
            </template>
            <ul class="impact-list">
              <li>
                <strong>当前数据会先自动备份：</strong>
                正式替换前，面板会先以本机主密钥创建一份“恢复前（pre_restore）”备份，保存在服务器备份目录中。
              </li>
              <li>
                <strong>恢复后所有人需要重新登录：</strong>
                所有在线管理会话将被立即清空，恢复完成后需使用账号凭证重新登录面板。
              </li>
              <li>
                <strong>密码、恢复码与定时口令将变回备份时的状态：</strong>
                备份点之后修改过的管理员密码、两步验证绑定、一次性恢复码以及定时备份加密口令均会回退到该备份创建时的内容。
              </li>
              <li>
                <strong>更换过凭证或新接入的设备可能需要重新接入：</strong>
                备份之后新接入的节点、或轮换过凭证的设备将无法沿用新凭证连接面板，需重新生成注册码接入；备份后新建的实例会保留在设备上并标记为“未记录的实例”，不会自动删除。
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
                fieldErrors.totp_code || '当前管理员已开启两步验证，请输入 6 位动态验证码或恢复码'
              "
            >
              <NInput
                v-model:value="credentials.totp_code"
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
              系统将先自动备份当前数据，再执行替换并重启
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

    <!-- 上传与校验阶段 -->
    <NCard v-else-if="phase === 'uploading'" size="small" class="status-card">
      <div class="status-panel">
        <div class="status-header">
          <NSpin size="small" />
          <h2 class="status-title">
            {{
              uploadProgress.percent >= 100
                ? '文件已上传，正在校验身份与备份包完整性…'
                : '正在上传备份文件…'
            }}
          </h2>
        </div>

        <NProgress
          type="line"
          :percentage="uploadProgress.percent"
          :indicator-placement="'inside'"
          processing
        />

        <div class="upload-stats mono">
          <span>
            已上传 {{ formatBytes(uploadProgress.loaded) }} / {{ formatBytes(uploadProgress.total) }}
          </span>
          <span>{{ uploadProgress.percent }}%</span>
        </div>

        <p class="status-hint">
          {{
            uploadProgress.percent >= 100
              ? '服务端正在验证您的身份权限、解压解密备份并创建恢复前自动备份，大文件可能需要较长时间，请勿关闭页面。'
              : '表单字段已按安全顺序提交，身份验证通过前不会写入目标数据。如需中止可点击下方取消上传。'
          }}
        </p>

        <div class="status-actions">
          <NButton type="error" secondary @click="cancelUpload">取消上传</NButton>
        </div>
      </div>
    </NCard>

    <!-- 错误处理阶段（非 422 字段定位错误） -->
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
            v-if="errorGuidance.kind === 'interrupted'"
            type="primary"
            @click="beginHealthPolling(60_000)"
          >
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            检测面板状态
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
            @click="retryFromError(4)"
          >
            <template #icon>
              <NIcon :component="RotateCcw" />
            </template>
            返回最终确认重试
          </NButton>
          <NButton quaternary @click="retryFromError(3)">修改密码或口令</NButton>
        </div>
      </div>
    </NCard>

    <!-- 202 后正在重启与健康轮询 -->
    <NCard v-else-if="phase === 'restarting'" size="small" class="status-card">
      <div class="status-panel" role="status" aria-live="polite">
        <div class="status-header">
          <NSpin size="small" />
          <h2 class="status-title">正在重启</h2>
        </div>

        <p class="status-hint">
          面板已接受恢复请求并自动备份了原数据，正在重启以切换到恢复后的数据库与主密钥。
          重启完成后将自动跳转到登录页。
        </p>

        <NAlert v-if="restartMessage" type="info" title="恢复生效提示">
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

    <!-- 重启健康检测超时 -->
    <NCard v-else-if="phase === 'restart_timeout'" size="small" class="status-card">
      <div class="status-panel">
        <NAlert type="warning" title="等待面板重启超时">
          <template #icon>
            <NIcon :component="AlertTriangle" />
          </template>
          <p class="error-summary">
            恢复包已提交成功，但超过预期时间仍未检测到面板恢复响应。请按以下排查步骤检查服务状态：
          </p>
          <ul class="error-tips">
            <li>
              确认容器或系统服务已配置自动重启（如 Docker <span class="mono">restart: unless-stopped</span> 或 systemd）；若进程退出后未自动拉起，请手动重启面板服务。
            </li>
            <li>
              查看面板启动日志，确认数据库切换（<span class="mono">restore-pending</span>）与迁移过程中无磁盘空间不足或权限错误。
            </li>
            <li>
              若该备份修改了 <span class="mono">ZFRP_PUBLIC_URL</span>、监听端口或反向代理配置，请改用恢复后的实际地址访问。
            </li>
          </ul>
        </NAlert>

        <div class="status-actions">
          <NButton type="primary" @click="beginHealthPolling(60_000)">
            <template #icon>
              <NIcon :component="RefreshCw" />
            </template>
            继续检测连接
          </NButton>
          <NButton secondary @click="goLoginManually">
            <template #icon>
              <NIcon :component="CheckCircle2" />
            </template>
            前往登录页
          </NButton>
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
