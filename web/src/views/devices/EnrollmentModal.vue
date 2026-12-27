<script setup lang="ts">
import { ArrowRight, CheckCircle2, KeyRound, RotateCcw, Terminal, Trash2 } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCheckbox,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NModal,
  NRadioButton,
  NRadioGroup,
  NSpace,
  useMessage,
} from 'naive-ui'
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, getFieldErrors, unwrap, type Schemas } from '@/api/client'
import { CopyButton, ErrorAlert } from '@/components'

type EnrollmentCreated = Schemas['EnrollmentCreated']
type NodeRole = Schemas['NodeRole']
type NodeItem = Schemas['Node']

const props = defineProps<{
  show: boolean
  targetNode?: NodeItem | null
  defaultRole?: NodeRole
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  created: [result: EnrollmentCreated]
  revoked: [id: string]
}>()

interface PreviousEnrollmentItem {
  id: string
  nodeName: string
  createdAt: string
}

const router = useRouter()
const message = useMessage()
const submitting = ref(false)
const submitError = ref<unknown>(null)
const result = ref<EnrollmentCreated | null>(null)
const settingsPublicUrl = ref<string | null>(null)
const previousEnrollments = ref<PreviousEnrollmentItem[]>([])
const revokingOldId = ref<string | null>(null)
const revokeOldError = ref<unknown>(null)
let settingsSeq = 0

const form = reactive({
  node_name: '',
  role: 'frpc' as NodeRole,
  expires_in_minutes: 30 as number | null,
  allow_insecure: false,
})

const isReEnroll = computed(() => Boolean(props.targetNode))
const fieldErrors = computed(() => getFieldErrors(submitError.value))

const effectivePanelUrl = computed(() => {
  const custom = settingsPublicUrl.value?.trim()
  if (custom) return custom
  return typeof window !== 'undefined' ? window.location.origin : ''
})

const isHttpPanelUrl = computed(
  () => Boolean(effectivePanelUrl.value) && !effectivePanelUrl.value.toLowerCase().startsWith('https://'),
)

const isCommandBlockedByHttp = computed(() =>
  Boolean(result.value?.install_command?.trimStart().startsWith('#')),
)

async function loadPanelUrlSetting() {
  const seq = ++settingsSeq
  try {
    const s = await unwrap(api.GET('/settings'))
    if (seq !== settingsSeq) return
    settingsPublicUrl.value = s.public_url?.trim() || null
  } catch {
    if (seq !== settingsSeq) return
    settingsPublicUrl.value = null
  }
}

watch(
  () => props.show,
  (open) => {
    if (open) {
      submitError.value = null
      result.value = null
      settingsPublicUrl.value = null
      previousEnrollments.value = []
      revokingOldId.value = null
      revokeOldError.value = null
      if (props.targetNode) {
        form.node_name = props.targetNode.name
        form.role = props.targetNode.role
      } else {
        form.node_name = ''
        form.role = props.defaultRole ?? 'frpc'
      }
      form.expires_in_minutes = 30
      form.allow_insecure = false
      void loadPanelUrlSetting()
    } else {
      settingsSeq += 1
      result.value = null
      submitError.value = null
      previousEnrollments.value = []
      revokingOldId.value = null
      revokeOldError.value = null
      form.allow_insecure = false
    }
  },
  { immediate: true },
)

const nextStepGuidance = computed(() => {
  const role = result.value?.enrollment.role ?? form.role
  if (role === 'frps') {
    return {
      text: '先复制上方「一次性注册码」与安装命令并在公网节点执行（脚本提示输入时粘贴注册码）。待设备显示“在线”后，前往「服务端」页面新建 frps 实例。',
      actionLabel: '前往「服务端」',
      to: { name: 'frps', query: { action: 'create' } },
    }
  }
  if (role === 'hybrid') {
    return {
      text: '先复制上方「一次性注册码」与安装命令并在目标设备执行（脚本提示输入时粘贴注册码）。设备上线后，可在「服务端」新建 frps，也可在此页为设备连接 frps。',
      actionLabel: '前往「服务端」',
      to: { name: 'frps' },
    }
  }
  return {
    text: '先复制上方「一次性注册码」与安装命令并在内网设备执行（脚本提示输入时粘贴注册码）。待设备显示“在线”后，点击「连接 frps」将其连接到服务端。',
    actionLabel: null,
    to: null,
  }
})

async function handleCreate() {
  submitError.value = null
  if (!isReEnroll.value && !form.node_name.trim()) {
    submitError.value = new Error('请填写节点名称')
    return
  }

  submitting.value = true
  try {
    const body: Schemas['EnrollmentCreate'] = {
      expires_in_minutes: form.expires_in_minutes ?? 30,
      allow_insecure: isHttpPanelUrl.value ? form.allow_insecure : false,
    }
    if (props.targetNode) {
      body.node_id = props.targetNode.id
    } else {
      body.node_name = form.node_name.trim()
      body.role = form.role
    }
    const created = await unwrap(api.POST('/enrollments', { body }))
    revokeOldError.value = null
    result.value = created
    emit('created', created)
  } catch (err) {
    submitError.value = err
  } finally {
    submitting.value = false
  }
}

function goBackToRecreate() {
  if (submitting.value || revokingOldId.value !== null) return
  const cur = result.value
  if (cur && !previousEnrollments.value.some((p) => p.id === cur.enrollment.id)) {
    previousEnrollments.value.push({
      id: cur.enrollment.id,
      nodeName: cur.enrollment.node_name,
      createdAt: cur.enrollment.created_at,
    })
  }
  submitError.value = null
  revokeOldError.value = null
  result.value = null
}

async function handleRevokeOldEnrollment(item: PreviousEnrollmentItem) {
  if (revokingOldId.value !== null) return
  revokingOldId.value = item.id
  revokeOldError.value = null
  try {
    await unwrap(
      api.DELETE('/enrollments/{id}', {
        params: { path: { id: item.id } },
      }),
    )
    previousEnrollments.value = previousEnrollments.value.filter((p) => p.id !== item.id)
    message.success(`已吊销旧注册码（${item.nodeName}）`)
    emit('revoked', item.id)
  } catch (err) {
    revokeOldError.value = err
  } finally {
    revokingOldId.value = null
  }
}

function close() {
  if (submitting.value) return
  result.value = null
  submitError.value = null
  emit('update:show', false)
}

function goNextRoute() {
  if (!nextStepGuidance.value.to) return
  result.value = null
  emit('update:show', false)
  void router.push(nextStepGuidance.value.to)
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="
      result
        ? '注册码已生成，请复制安装命令'
        : isReEnroll
          ? `重新接入节点：${targetNode?.name}`
          : '创建节点注册码'
    "
    :aria-label="
      result
        ? '注册码已生成，请复制安装命令'
        : isReEnroll
          ? `重新接入节点：${targetNode?.name}`
          : '创建节点注册码'
    "
    :mask-closable="!submitting && !result"
    :close-on-esc="!submitting && !result"
    :closable="!submitting"
    style="width: min(640px, calc(100vw - 24px))"
    @update:show="(v) => !v && close()"
  >
    <div v-if="!result" class="enroll-form">
      <NAlert
        v-if="previousEnrollments.length > 0"
        type="warning"
        title="之前生成的注册码在到期前仍有效"
      >
        <div class="insecure-confirm-box">
          <span>
            重新创建不会自动使旧注册码失效；旧注册码在到期或被使用前仍可接入设备。如需立即作废，请点击下方吊销，或稍后在「注册码」页签管理：
          </span>
          <ErrorAlert :error="revokeOldError" />
          <div class="old-enroll-list">
            <div v-for="old in previousEnrollments" :key="old.id" class="old-enroll-row">
              <span class="mono">{{ old.nodeName }} · {{ old.id }}</span>
              <NButton
                size="small"
                type="error"
                secondary
                :loading="revokingOldId === old.id"
                :disabled="revokingOldId !== null && revokingOldId !== old.id"
                @click="handleRevokeOldEnrollment(old)"
              >
                <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
                一键吊销旧注册码
              </NButton>
            </div>
          </div>
        </div>
      </NAlert>

      <NAlert v-if="isReEnroll && targetNode" type="info" class="mb-alert">
        将为已有节点「{{ targetNode.name }}」生成重新接入的一次性注册码；设备完成接入后，旧凭证自动失效。
      </NAlert>

      <ErrorAlert :error="submitError" />

      <NForm label-placement="top" :disabled="submitting" @submit.prevent="handleCreate">
        <NFormItem
          v-if="!isReEnroll"
          label="节点名称"
          required
          :validation-status="fieldErrors.node_name ? 'error' : undefined"
          :feedback="fieldErrors.node_name"
        >
          <NInput
            v-model:value="form.node_name"
            placeholder="例如：香港公网机 / 公司 NAS"
            maxlength="64"
          />
        </NFormItem>

        <NFormItem
          v-if="!isReEnroll"
          label="节点用途（role）"
          required
          :validation-status="fieldErrors.role ? 'error' : undefined"
          :feedback="fieldErrors.role"
        >
          <NRadioGroup v-model:value="form.role">
            <NRadioButton value="frpc">frpc（内网设备）</NRadioButton>
            <NRadioButton value="frps">frps（公网服务端）</NRadioButton>
            <NRadioButton value="hybrid">hybrid（两者兼有）</NRadioButton>
          </NRadioGroup>
        </NFormItem>

        <NFormItem
          label="注册码有效期（分钟）"
          :validation-status="fieldErrors.expires_in_minutes ? 'error' : undefined"
          :feedback="fieldErrors.expires_in_minutes || '范围 5–1440 分钟，默认 30 分钟，用后立即失效'"
        >
          <NInputNumber
            v-model:value="form.expires_in_minutes"
            :min="5"
            :max="1440"
            :precision="0"
            style="width: 100%"
          />
        </NFormItem>

        <NAlert v-if="isHttpPanelUrl" type="warning" title="面板使用 HTTP 地址，存在明文传输风险">
          <div class="insecure-confirm-box">
            <span>
              当前面板地址（<span class="mono">{{ effectivePanelUrl }}</span>）未使用 HTTPS，注册码及节点凭证将在网络中明文传输。未勾选时仍可生成注册码，但单文件安装命令与 Docker Compose 均无法通过 HTTP 连接面板；勾选确认风险后创建即可获取完整安装命令与 Compose 配置（allow_insecure=true）。
            </span>
            <NCheckbox v-model:checked="form.allow_insecure" :disabled="submitting">
              我已了解明文传输风险，允许通过 HTTP 传输注册码和凭证以生成安装命令（allow_insecure）
            </NCheckbox>
          </div>
        </NAlert>
      </NForm>
    </div>

    <div v-else class="enroll-result">
      <NAlert type="warning" title="请立即复制注册码与安装命令（注册码只显示一次）">
        单文件安装命令不含注册码，运行时按提示粘贴下方注册码。Docker Compose 示例已包含注册码，请私密保存，不要分享；关闭窗口后无法再次查看。
      </NAlert>

      <div class="cmd-block">
        <div class="cmd-header">
          <span class="cmd-label">
            <NIcon :component="KeyRound" :size="15" aria-hidden="true" />
            一次性注册码（执行命令出现输入提示时粘贴）
          </span>
          <CopyButton :text="result.code" label="复制注册码" type="primary" />
        </div>
        <pre class="cmd-pre mono">{{ result.code }}</pre>
      </div>

      <NAlert
        v-if="previousEnrollments.length > 0"
        type="warning"
        title="重新创建提示：旧注册码在到期前仍有效"
      >
        <div class="insecure-confirm-box">
          <span>
            重新创建不会自动作废此前生成的注册码，旧注册码在到期前仍可用于接入设备。若不需要旧注册码，请一键吊销：
          </span>
          <ErrorAlert :error="revokeOldError" />
          <div class="old-enroll-list">
            <div v-for="old in previousEnrollments" :key="old.id" class="old-enroll-row">
              <span class="mono">{{ old.nodeName }} · {{ old.id }}</span>
              <NButton
                size="small"
                type="error"
                secondary
                :loading="revokingOldId === old.id"
                :disabled="revokingOldId !== null && revokingOldId !== old.id"
                @click="handleRevokeOldEnrollment(old)"
              >
                <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
                一键吊销旧注册码
              </NButton>
            </div>
          </div>
        </div>
      </NAlert>

      <NAlert v-if="isCommandBlockedByHttp" type="warning" title="未生成可执行安装命令与 Docker Compose">
        <div class="insecure-confirm-box">
          <span>
            {{ result.install_command.replace(/^#\s*/, '') }} 未开启「允许明文传输」时，Agent 会拒绝使用 HTTP 地址连接，单文件安装命令与 Docker Compose 均无法直接使用。请配置 HTTPS，或点击「返回重新创建」勾选「允许明文传输」后再生成安装命令与 Compose（若不需要当前注册码，也可一并吊销）。
          </span>
        </div>
      </NAlert>

      <template v-else>
        <div class="cmd-block">
          <div class="cmd-header">
            <span class="cmd-label">
              <NIcon :component="Terminal" :size="15" aria-hidden="true" />
              单文件一键安装命令（不含注册码，运行时粘贴）
            </span>
            <CopyButton :text="result.install_command" label="复制安装命令" />
          </div>
          <pre class="cmd-pre mono">{{ result.install_command }}</pre>
        </div>

        <div class="cmd-block">
          <div class="cmd-header">
            <span class="cmd-label">Docker Compose 示例（已填入面板地址和注册码）</span>
            <CopyButton :text="result.compose" label="复制 Compose" />
          </div>
          <pre class="cmd-pre cmd-pre--compose mono">{{ result.compose }}</pre>
          <div class="cmd-hint">
            <ol class="cmd-steps">
              <li>
                保存为 <code class="cmd-code">docker-compose.agent.yml</code>，权限设为
                <code class="cmd-code">600</code>
              </li>
              <li>
                启动：<code class="cmd-code">docker compose -f docker-compose.agent.yml up -d</code>
              </li>
              <li>
                设备上线后，删除 <code class="cmd-code">ZFRP_ENROLL_CODE</code>
                一行，再次执行上面的启动命令（会自动重建容器）；保留
                <code class="cmd-code">./agent-data</code> 目录
              </li>
            </ol>
          </div>
        </div>
      </template>

      <NAlert type="success" title="下一步操作提示">
        <template #icon>
          <NIcon :component="CheckCircle2" aria-hidden="true" />
        </template>
        <div class="next-tip">
          <span>{{ nextStepGuidance.text }}</span>
          <NButton
            v-if="nextStepGuidance.actionLabel"
            size="small"
            type="primary"
            secondary
            @click="goNextRoute"
          >
            {{ nextStepGuidance.actionLabel }}
            <template #icon>
              <NIcon :component="ArrowRight" aria-hidden="true" />
            </template>
          </NButton>
        </div>
      </NAlert>
    </div>

    <template #footer>
      <NSpace justify="end">
        <template v-if="!result">
          <NButton :disabled="submitting" @click="close">取消</NButton>
          <NButton type="primary" :loading="submitting" @click="handleCreate">
            生成注册码与安装命令
          </NButton>
        </template>
        <template v-else>
          <NButton secondary @click="goBackToRecreate">
            <template #icon><NIcon :component="RotateCcw" aria-hidden="true" /></template>
            返回重新创建
          </NButton>
          <NButton type="primary" @click="close">我已复制，关闭</NButton>
        </template>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.enroll-form,
.enroll-result {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.mb-alert {
  margin-bottom: 4px;
}

.insecure-confirm-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.old-enroll-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.old-enroll-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.cmd-block {
  border: 1px solid var(--zfrp-border);
  border-radius: 6px;
  background-color: var(--zfrp-surface-muted);
  overflow: hidden;
}

.cmd-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 8px 12px;
  border-bottom: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface);
}

.cmd-label {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  font-weight: 600;
}

.cmd-pre {
  margin: 0;
  padding: 10px 12px;
  font-size: 12.5px;
  line-height: 1.5;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  max-height: 180px;
  overflow-y: auto;
}

.cmd-pre--compose {
  max-height: 360px;
}

.cmd-hint {
  padding: 10px 12px;
  border-top: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface);
  color: var(--zfrp-text-muted);
  font-size: 13px;
  line-height: 1.6;
}

.cmd-steps {
  margin: 0;
  padding-left: 18px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.cmd-code {
  font-family: var(--zfrp-font-mono);
  font-size: 12px;
  line-height: 1.4;
  padding: 1px 5px;
  border-radius: 4px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  color: var(--zfrp-text);
  overflow-wrap: anywhere;
}

.next-tip {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
</style>
