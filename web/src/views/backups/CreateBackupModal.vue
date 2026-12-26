<script setup lang="ts">
import { ShieldAlert } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NModal,
  NSpace,
  useMessage,
  type FormInst,
  type FormRules,
} from 'naive-ui'
import { onUnmounted, reactive, ref, watch } from 'vue'
import { api, getFieldErrors, unwrap } from '@/api/client'
import { ErrorAlert } from '@/components'
import { getUtf8ByteLength, type BackupItem } from './backupApi'

const props = defineProps<{
  show: boolean
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  created: [backup: BackupItem]
}>()

const message = useMessage()
const formRef = ref<FormInst | null>(null)
const submitting = ref(false)
const submitError = ref<unknown>(null)
const fieldErrors = ref<Record<string, string>>({})

const form = reactive({
  passphrase: '',
  confirm_passphrase: '',
})

const rules: FormRules = {
  passphrase: [
    { required: true, message: '请设置备份加密口令', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => [...value].length >= 10,
      message: '备份口令至少需要 10 个字符',
      trigger: ['blur', 'input'],
    },
    {
      validator: (_rule, value: string) => getUtf8ByteLength(value) <= 4096,
      message: '备份口令长度不能超过 4096 字节',
      trigger: ['blur', 'input'],
    },
  ],
  confirm_passphrase: [
    { required: true, message: '请再次输入备份口令以确认', trigger: ['blur', 'input'] },
    {
      validator: (_rule, value: string) => value === form.passphrase,
      message: '两次输入的备份口令不一致',
      trigger: ['blur', 'input'],
    },
  ],
}

function clearSecrets() {
  form.passphrase = ''
  form.confirm_passphrase = ''
  submitError.value = null
  fieldErrors.value = {}
}

watch(
  () => props.show,
  (open, prevOpen) => {
    if (!open && prevOpen) {
      clearSecrets()
    } else if (open) {
      submitError.value = null
      fieldErrors.value = {}
    }
  },
  { immediate: true },
)

function closeModal() {
  if (submitting.value) return
  clearSecrets()
  emit('update:show', false)
}

async function handleSubmit() {
  submitError.value = null
  fieldErrors.value = {}
  try {
    await formRef.value?.validate()
  } catch {
    return
  }

  submitting.value = true
  try {
    const created = await unwrap(
      api.POST('/backups', {
        body: { passphrase: form.passphrase },
      }),
    )
    clearSecrets()
    emit('update:show', false)
    emit('created', created)
    message.success('备份任务已创建，正在后台加密生成')
  } catch (err) {
    submitError.value = err
    fieldErrors.value = getFieldErrors(err)
  } finally {
    submitting.value = false
  }
}

onUnmounted(() => {
  clearSecrets()
})

defineExpose({ clearSecrets })
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    title="立即创建加密备份"
    aria-label="立即创建加密备份"
    :mask-closable="!submitting"
    :close-on-esc="!submitting"
    :closable="!submitting"
    style="width: min(520px, calc(100vw - 24px))"
    @update:show="(val) => !val && closeModal()"
  >
    <div class="create-backup-body">
      <NAlert type="warning" title="请妥善保存备份文件与加密口令">
        <template #icon>
          <NIcon :component="ShieldAlert" aria-hidden="true" />
        </template>
        <ul class="create-backup-notes">
          <li>备份文件包含数据库快照与主密钥等<strong>敏感数据</strong>，请下载后保存在安全位置。</li>
          <li>口令仅用于加密此次备份，<strong>面板不会保存也不会回显该口令</strong>。</li>
          <li><strong>一旦忘记口令，将永远无法解密和恢复该备份文件。</strong></li>
        </ul>
      </NAlert>

      <ErrorAlert :error="submitError" />

      <NForm
        ref="formRef"
        :model="form"
        :rules="rules"
        label-placement="top"
        @submit.prevent="handleSubmit"
      >
        <NFormItem
          label="备份加密口令"
          path="passphrase"
          :label-props="{ for: 'create-backup-passphrase' }"
          :validation-status="fieldErrors.passphrase ? 'error' : undefined"
          :feedback="fieldErrors.passphrase || '至少 10 个字符，建议使用高强度随机口令'"
        >
          <NInput
            v-model:value="form.passphrase"
            type="password"
            show-password-on="click"
            placeholder="请输入至少 10 位备份口令"
            :input-props="{ id: 'create-backup-passphrase', autocomplete: 'new-password' }"
            :disabled="submitting"
          />
        </NFormItem>

        <NFormItem
          label="确认备份口令"
          path="confirm_passphrase"
          :label-props="{ for: 'create-backup-passphrase-confirm' }"
        >
          <NInput
            v-model:value="form.confirm_passphrase"
            type="password"
            show-password-on="click"
            placeholder="请再次输入相同的备份口令"
            :input-props="{ id: 'create-backup-passphrase-confirm', autocomplete: 'new-password' }"
            :disabled="submitting"
          />
        </NFormItem>

        <NSpace justify="end" class="create-backup-actions">
          <NButton :disabled="submitting" @click="closeModal">取消</NButton>
          <NButton type="primary" attr-type="submit" :loading="submitting">开始备份</NButton>
        </NSpace>
      </NForm>
    </div>
  </NModal>
</template>

<style scoped>
.create-backup-body {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.create-backup-notes {
  margin: 0;
  padding-left: 18px;
  font-size: 13px;
  line-height: 1.6;
}

.create-backup-actions {
  margin-top: 8px;
}
</style>
