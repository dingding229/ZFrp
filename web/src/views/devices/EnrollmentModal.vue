<script setup lang="ts">
import { ArrowRight, CheckCircle2, Terminal } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NModal,
  NRadioButton,
  NRadioGroup,
  NSpace,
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
}>()

const router = useRouter()
const submitting = ref(false)
const submitError = ref<unknown>(null)
const result = ref<EnrollmentCreated | null>(null)

const form = reactive({
  node_name: '',
  role: 'frpc' as NodeRole,
  expires_in_minutes: 30 as number | null,
})

const isReEnroll = computed(() => Boolean(props.targetNode))
const fieldErrors = computed(() => getFieldErrors(submitError.value))

watch(
  () => props.show,
  (open) => {
    if (open) {
      submitError.value = null
      result.value = null
      if (props.targetNode) {
        form.node_name = props.targetNode.name
        form.role = props.targetNode.role
      } else {
        form.node_name = ''
        form.role = props.defaultRole ?? 'frpc'
      }
      form.expires_in_minutes = 30
    } else {
      result.value = null
      submitError.value = null
    }
  },
  { immediate: true },
)

const nextStepGuidance = computed(() => {
  const role = result.value?.enrollment.role ?? form.role
  if (role === 'frps') {
    return {
      text: '在公网节点执行上方安装命令。待设备在列表显示“在线”后，前往「服务端」页面新建 frps 实例。',
      actionLabel: '前往「服务端」',
      to: { name: 'frps', query: { action: 'create' } },
    }
  }
  if (role === 'hybrid') {
    return {
      text: '在目标设备执行上方安装命令。设备上线后，可在「服务端」新建 frps，也可在此页为设备连接 frps。',
      actionLabel: '前往「服务端」',
      to: { name: 'frps' },
    }
  }
  return {
    text: '在内网设备执行上方安装命令。待设备显示“在线”后，点击「连接 frps」将其连接到服务端。',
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
    }
    if (props.targetNode) {
      body.node_id = props.targetNode.id
    } else {
      body.node_name = form.node_name.trim()
      body.role = form.role
    }
    const created = await unwrap(api.POST('/enrollments', { body }))
    result.value = created
    emit('created', created)
  } catch (err) {
    submitError.value = err
  } finally {
    submitting.value = false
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
    :mask-closable="!submitting && !result"
    :close-on-esc="!submitting && !result"
    :closable="!submitting"
    style="width: min(640px, calc(100vw - 24px))"
    @update:show="(v) => !v && close()"
  >
    <div v-if="!result" class="enroll-form">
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
      </NForm>
    </div>

    <div v-else class="enroll-result">
      <NAlert type="warning" title="请立即保存或执行命令">
        注册码原文只在此时展示一次，关闭窗口后将无法再次查看完整命令。
      </NAlert>

      <div class="cmd-block">
        <div class="cmd-header">
          <span class="cmd-label">一次性注册码</span>
          <CopyButton :text="result.code" label="复制注册码" />
        </div>
        <pre class="cmd-pre mono">{{ result.code }}</pre>
      </div>

      <div class="cmd-block">
        <div class="cmd-header">
          <span class="cmd-label">
            <NIcon :component="Terminal" :size="15" aria-hidden="true" />
            单文件一键安装命令
          </span>
          <CopyButton :text="result.install_command" label="复制安装命令" type="primary" />
        </div>
        <pre class="cmd-pre mono">{{ result.install_command }}</pre>
      </div>

      <div class="cmd-block">
        <div class="cmd-header">
          <span class="cmd-label">Docker Compose 示例</span>
          <CopyButton :text="result.compose" label="复制 Compose" />
        </div>
        <pre class="cmd-pre mono">{{ result.compose }}</pre>
      </div>

      <NAlert type="success" title="下一步操作提示">
        <template #icon>
          <NIcon :component="CheckCircle2" />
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
              <NIcon :component="ArrowRight" />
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
  padding: 8px 10px;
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
  word-break: break-all;
  max-height: 180px;
  overflow-y: auto;
}

.next-tip {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
</style>
